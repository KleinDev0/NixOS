package main

// Create NixOS LXC containers, give them their secrets and switch each to
// nixosConfigurations.<host>. Port of deploy-lxc.sh.
//
// Order matters: every selected host's secrets are rendered BEFORE anything
// is created, so a bad token or reference stops the run with nothing
// half-made. headscale goes first. The tailnet join comes last per host and
// only warns on failure.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/KleinDev0/NixOS/cli/state"
	"github.com/KleinDev0/NixOS/cli/tui"
)

type rebuildSource struct {
	mode      string // "github" or "local"
	flakeBase string
	rev       string // the commit, or the snapshot of the checkout, to build
	why       string // local: why it is
	// unpushed: files the container's system is built from that differ from
	// the default branch at place (GitHub or Gitea), where the nightly upgrade
	// gets them.
	unpushed []string
	place    string
}

// decideRebuildSource: a clean checkout whose commit is on the public repo is
// built from github:<owner>/<repo>/<commit>. Anything else is built from the
// checkout as it is on disk: a snapshot of it is streamed into the container.
// With Gitea that is always so: a new container can't reach it yet, and Gitea
// itself has to be repairable from here.
func decideRebuildSource(ctx context.Context, r *Repo, hosts []string) (rebuildSource, error) {
	src := rebuildSource{mode: "local", flakeBase: "path:/root/nixos-configs"}
	if err := requireCmds("git"); err != nil {
		return src, err
	}
	from, err := r.source()
	if err != nil {
		return src, err
	}
	src.place = from.place()
	git := func(args ...string) (string, error) {
		var out bytes.Buffer
		// git never asks: no terminal prompt for credentials.
		err := runCmd("git", args, cmdOpts{ctx: ctx, dir: r.Root, stdout: &out, stderr: io.Discard, env: append(scrubbedEnv(), "GIT_TERMINAL_PROMPT=0")})
		return strings.TrimSpace(out.String()), err
	}
	head, err := git("rev-parse", "HEAD")
	if err != nil {
		return src, fmt.Errorf("git rev-parse HEAD failed in %s", r.Root)
	}
	changed, err := git("status", "--porcelain", "--untracked-files=no")
	if errors.Is(err, errCancelled) {
		return src, err
	}
	if err != nil {
		return src, fmt.Errorf("git status failed in %s", r.Root)
	}
	if changed != "" {
		// A commit object holding the tracked files as they are now. No
		// branch, stash or file is touched.
		snap, err := git("-c", "user.name=nixlxc", "-c", "user.email=nixlxc@localhost", "stash", "create")
		if errors.Is(err, errCancelled) {
			return src, err
		}
		if err != nil || snap == "" {
			return src, fmt.Errorf("git could not take a snapshot of %s. Is a merge unfinished there?", r.Root)
		}
		src.rev, src.why = snap, "it has changes that are not committed"
	} else if src.rev = head; from.Source == sourceGitea {
		src.why = "that also works when Gitea doesn't"
	} else {
		// Anonymous probe: succeeds only if the repo is public. No credentials.
		_, err := git("-c", "credential.helper=", "ls-remote", "--exit-code", "https://github.com/"+from.GitHub+".git", "HEAD")
		if err == nil {
			_, _ = git("fetch", "--quiet", "origin")
			on, _ := git("branch", "-r", "--contains", head)
			if on != "" {
				src.mode, src.flakeBase = "github", "github:"+from.GitHub+"/"+head
			} else {
				src.why = "its commit is not on GitHub"
			}
		} else {
			src.why = "the repo can't be read on GitHub without a login"
		}
		if ctx != nil && ctx.Err() != nil {
			return src, errCancelled
		}
	}
	if from.Source == sourceGitea {
		r.fetchOrigin(ctx)
		if ctx != nil && ctx.Err() != nil {
			return src, errCancelled
		}
	}
	args := []string{"diff", "--name-only", "origin/HEAD", src.rev, "--", "flake.nix", "flake.lock", "site.nix", repoSourceFile, "modules", "certs"}
	for _, h := range hosts {
		args = append(args, "hosts/"+h)
	}
	if out, err := git(args...); err == nil && out != "" {
		src.unpushed = strings.Split(out, "\n")
	}
	return src, nil
}

// pushCheckout streams `git archive` of the snapshot (tracked files only, no
// .git, no credentials) into the container and unpacks it at
// /root/nixos-configs.
func pushCheckout(r *Repo, cl *Cluster, vmid, rev string) error {
	node, err := cl.nodeOf(vmid)
	if err != nil {
		return err
	}
	var tar bytes.Buffer
	if err := runCmd("git", []string{"archive", "--format=tar", rev}, cmdOpts{stdout: &tar, dir: r.Root}); err != nil {
		return fmt.Errorf("git archive failed")
	}
	script := `umask 077
f=$(mktemp -p /tmp nixos-configs.XXXXXXXX) || exit 1
trap 'rm -f -- "$f"' EXIT
trap 'exit 129' HUP INT TERM PIPE
cat >"$f" && pct push "$1" "$f" /root/nixos-configs.tar --perms 600`
	if err := cl.run(node, shjoin("bash", "-c", script, "nixlxc-checkout", vmid), cmdOpts{stdin: &tar}); err != nil {
		return fmt.Errorf("copying the checkout into %s failed", vmid)
	}
	return cl.ctExec(vmid, "rm -rf /root/nixos-configs && mkdir -p /root/nixos-configs && tar -xf /root/nixos-configs.tar -C /root/nixos-configs && rm /root/nixos-configs.tar", cmdOpts{})
}

// preflight: non-secret checks on the target node before anything is asked
// or created: the storages, the network bridges, the base image, the CA's
// root certificate, and the host's NAS mounts (mounted from the right export,
// marker visible). Blockers say what to fix. upload is the path the base image
// has to be uploaded to, when it isn't on the node yet.
func preflight(ctx context.Context, r *Repo, cl *Cluster, cfg *Config, node, host string, c ContainerConf) (blockers []string, upload string, err error) {
	// pvesm path only says where a volume would be, not whether it is there.
	script := `p=$(pvesm path "$1" 2>/dev/null) || p=
case $p in /*) echo "path=$p"; [ ! -s "$p" ] || echo "present=yes" ;; esac
pvesm status --content rootdir 2>/dev/null | awk 'NR > 1 && $3 == "active" { print "store=" $1 }'
[ ! -d "/sys/class/net/$2" ] || echo "bridge=yes"`
	out, err := cl.outputCtx(ctx, node, shjoin("bash", "-c", script, "nixlxc-preflight", c["TEMPLATE"], c["BRIDGE"]))
	if err != nil {
		return nil, "", err
	}
	got := map[string]string{}
	var stores []string
	for _, l := range strings.Split(string(out), "\n") {
		k, v, _ := strings.Cut(l, "=")
		got[k] = v
		if k == "store" {
			stores = append(stores, printable(v))
		}
	}
	conf := "hosts/" + host + "/container.conf"
	switch {
	case got["path"] == "":
		blockers = append(blockers, fmt.Sprintf("%s: %s has no usable storage for the base image %s. Set TEMPLATE in %s to a storage it has.", host, node, c["TEMPLATE"], conf))
	case got["present"] == "yes":
	case strings.HasSuffix(c["TEMPLATE"], ":vztmpl/"+baseImageFile):
		upload = got["path"]
	default:
		blockers = append(blockers, fmt.Sprintf("%s: the container template %s isn't on %s. Upload it there, or remove TEMPLATE from %s to use the image nixlxc builds.", host, c["TEMPLATE"], node, conf))
	}
	// An empty list means the reply wasn't understood; pct create will tell.
	if len(stores) > 0 && !contains(stores, c["STORAGE"]) {
		blockers = append(blockers, fmt.Sprintf("%s: %s has no active storage called %s that can hold container disks. Set STORAGE in %s to one it has: %s.", host, node, c["STORAGE"], conf, strings.Join(stores, ", ")))
	}
	cert, ours, err := r.certPreflight(ctx, cl, node, host, c, got["bridge"] == "yes")
	if err != nil {
		return nil, "", err
	}
	blockers = append(blockers, cert...)
	if got["bridge"] != "yes" && !ours {
		blockers = append(blockers, fmt.Sprintf("%s: %s has no network bridge called %s. Set BRIDGE in %s to one it has.", host, node, c["BRIDGE"], conf))
	}
	nas, err := nasPreflight(ctx, cl, cfg, node, host, c)
	return append(blockers, nas...), upload, err
}

// nasPreflight: whether the host's NAS datasets are ready on the node.
func nasPreflight(ctx context.Context, cl *Cluster, cfg *Config, node, host string, c ContainerConf) (blockers []string, err error) {
	var apps []string
	for _, u := range nasUses(host, c) {
		apps = append(apps, u.App)
	}
	if len(apps) == 0 {
		return nil, nil
	}
	rows, err := probeNode(ctx, cl, node, apps)
	if err != nil {
		return nil, err
	}
	for _, app := range apps {
		ex := nasExpectFor(cfg, app)
		s := nasNodeState(node, rows[app], ex)
		switch {
		case !s.Mounted:
			blockers = append(blockers, fmt.Sprintf("%s: %s is not mounted on %s. Set up the NAS mounts first (the NAS tab, or nixlxc nas).", host, ex.Where, node))
		case !s.SourceMatches:
			blockers = append(blockers, fmt.Sprintf("%s: %s Set up the NAS mounts again so it is mounted from the right export (the NAS tab, or nixlxc nas).", host, s.Problem))
		case s.Marker != state.Yes:
			blockers = append(blockers, fmt.Sprintf("%s: %s is mounted on %s but its %s marker isn't visible. Let nixlxc create it (the NAS tab, or nixlxc nas). If the marker already exists on the NAS, check the share's Mapall User and Group (docs/deploy.md).", host, ex.Where, node, nasMarker))
		}
	}
	return blockers, nil
}

// baseImageFile: the image this repo builds (.#lxc-template), as it is named
// on the nodes.
const baseImageFile = "nixos-lxc-template.tar.xz"

// uploadBaseImage builds the base image on this machine and copies it to the
// node, as the template volume volid.
func uploadBaseImage(r *Repo, cl *Cluster, node, volid string) error {
	stepf("Building the base image on this machine")
	defer cl.keepAlive(node)()
	var out bytes.Buffer
	if err := runCmd("nix", []string{"--extra-experimental-features", "nix-command flakes", "build", "--no-link", "--print-out-paths", ".#lxc-template"}, cmdOpts{dir: r.Root, stdout: &out}); err != nil {
		if errors.Is(err, errCancelled) {
			return err
		}
		return errors.New("building the base image failed (nix build .#lxc-template). Nothing was created")
	}
	files, _ := filepath.Glob(filepath.Join(strings.TrimSpace(out.String()), "tarball", "*.tar.xz"))
	if len(files) != 1 {
		return errors.New("nix build .#lxc-template did not produce exactly one image. Nothing was created")
	}
	f, err := os.Open(files[0])
	if err != nil {
		return err
	}
	defer f.Close()
	sum := sha256.New()
	size, err := io.Copy(sum, f)
	if err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	stepf("Uploading the base image to %s", node)
	logf("%d MB, to %s", size/1000000, volid)
	// Into a temporary file first, checked, then moved into place: a broken
	// upload never looks like an image.
	script := `umask 022
p=$(pvesm path "$1") || exit 1
case $p in /*) ;; *) echo "no path for $1" >&2; exit 1 ;; esac
mkdir -p "${p%/*}" && t=$(mktemp "$p.XXXXXXXX") || exit 1
trap 'rm -f -- "$t"' EXIT
trap 'exit 129' HUP INT TERM PIPE
cat >"$t" || exit 1
[ "$(sha256sum <"$t")" = "$2  -" ] || { echo "the copy did not arrive complete" >&2; exit 1; }
chmod 644 "$t" && mv -f -- "$t" "$p"`
	var e bytes.Buffer
	if err := cl.run(node, shjoin("bash", "-c", script, "nixlxc-image", volid, hex.EncodeToString(sum.Sum(nil))), cmdOpts{stdin: &uploadProgress{r: f, size: size}, stderr: &e}); err != nil {
		if errors.Is(err, errCancelled) {
			return err
		}
		return fmt.Errorf("uploading the base image to %s failed: %s. Nothing was created", node, lastLine(e.String()))
	}
	logf("the base image is on %s now; later deploys there reuse it", node)
	return nil
}

// uploadProgress logs every quarter of the way.
type uploadProgress struct {
	r          io.Reader
	size, sent int64
	quarters   int64
}

func (u *uploadProgress) Read(b []byte) (int, error) {
	n, err := u.r.Read(b)
	u.sent += int64(n)
	if q := u.sent * 4 / max(u.size, 1); q > u.quarters && q < 4 {
		u.quarters = q
		logf("%d%% sent", q*25)
	}
	return n, err
}

// nodeChecks: what the target node itself needs. blocker is set when the
// node isn't ready.
func nodeChecks(ctx context.Context, cl *Cluster, node string) (string, error) {
	script := `for c in pct pvesh pvesm mountpoint findmnt; do command -v "$c" >/dev/null || { echo "the command $c is missing"; exit 3; }; done
test -e /dev/net/tun || { echo "/dev/net/tun is missing"; exit 3; }`
	var out bytes.Buffer
	err := cl.run(node, shjoin("bash", "-c", script), cmdOpts{ctx: ctx, stdout: &out, stderr: io.Discard})
	var ee interface{ ExitCode() int }
	if errors.As(err, &ee) && ee.ExitCode() == 3 {
		return fmt.Sprintf("%s is not ready for containers: %s.", node, lastLine(out.String())), nil
	}
	return "", err
}

func waitRunning(cl *Cluster, node, vmid string) error {
	for i := 0; i < 30; i++ {
		out, err := cl.output(node, shjoin("pct", "status", vmid))
		if err == nil && strings.Contains(string(out), "status: running") {
			return nil
		}
		if opCancelled() {
			return errCancelled
		}
		sleepOp(2 * time.Second)
	}
	return fmt.Errorf("container %s did not reach 'running'", vmid)
}

func waitDNS(cl *Cluster, vmid string) error {
	logf("waiting for network and DNS inside %s", vmid)
	for i := 0; i < 60; i++ {
		if cl.ctExec(vmid, "getent hosts github.com && getent hosts cache.nixos.org", cmdOpts{stdout: io.Discard, stderr: io.Discard}) == nil {
			return nil
		}
		if opCancelled() {
			return errCancelled
		}
		sleepOp(3 * time.Second)
	}
	return fmt.Errorf("no working DNS inside container %s after 3 minutes (check bridge/VLAN/DHCP)", vmid)
}

// pushSecrets: the host's rendered files into /var/lib/secrets (0600, root).
func pushSecrets(cl *Cluster, rs *renderSet, host, vmid string) error {
	svcs := rs.svcs[host]
	if len(svcs) == 0 {
		return nil
	}
	// pct push needs the target directory to exist.
	if err := cl.ctExec(vmid, shjoin("install", "-d", "-m", "0700", "-o", "root", "-g", "root", secretsDirInCT), cmdOpts{}); err != nil {
		return fmt.Errorf("%s: creating %s in the container failed", host, secretsDirInCT)
	}
	for _, svc := range svcs {
		logf("%s: pushing %s.env", host, svc)
		f, err := os.Open(rs.file(host, svc))
		if err != nil {
			return err
		}
		err = cl.ctPush(vmid, secretsDirInCT+"/"+svc+".env", f)
		f.Close()
		if err != nil {
			return fmt.Errorf("%s: pushing %s.env failed", host, svc)
		}
	}
	return nil
}

// --- admin SSH key ------------------------------------------------------------
// The key isn't in Nix, so NixOS's "nobody can log in" build check is off
// (modules/base.nix). These checks replace it: no deploy finishes without
// the key rendered, pushed and installed.

const (
	adminSSHSvc     = "admin-ssh" // secrets/common/admin-ssh.env.tmpl
	adminKeysDirCT  = "/var/lib/ssh-authorized-keys"
	tailnetTags     = "tag:services"
	preauthKeyTTL   = "10m"
	deployKeyTTL    = "2h" // made before the build, used after it
	keyFileInCT     = secretsDirInCT + "/tailscale-authkey"
	headscaleEnvCT  = secretsDirInCT + "/headscale.env"
	headscaleURLVar = "HEADSCALE_SERVER_URL"
)

func requireAdminRendered(rs *renderSet, host string) error {
	for _, s := range rs.svcs[host] {
		if s == adminSSHSvc {
			return nil
		}
	}
	return fmt.Errorf("%s: %s.env was not rendered (is secrets/common/%s.env.tmpl missing?). Without it every SSH login is refused", host, adminSSHSvc, adminSSHSvc)
}

// installAdminSSH re-runs the admin-ssh unit and checks that a key landed.
// The restart is required: the template image has the identical unit, which
// was skipped at its first boot (no env file yet), and `nixos-rebuild switch`
// doesn't start a unit whose definition didn't change.
func installAdminSSH(cl *Cluster, vmid string) error {
	_ = cl.ctExec(vmid, "systemctl restart "+adminSSHSvc+".service", cmdOpts{stderr: io.Discard})
	return cl.ctExec(vmid, "systemctl is-active --quiet "+adminSSHSvc+".service && find "+adminKeysDirCT+" -maxdepth 1 -type f -size +0 | grep -q .", cmdOpts{stderr: io.Discard})
}

// --- the plan -------------------------------------------------------------------

func (b *backend) PlanDeploy(ctx context.Context, hosts []string, node string) (state.Plan, error) {
	p := state.Plan{Title: "Deploy"}
	for _, h := range hosts {
		if err := b.repo.ValidateHost(h); err != nil {
			return p, err
		}
	}
	if node != "" && !validNode(node) {
		return p, fmt.Errorf("%q is not a valid node name", printable(node))
	}
	cfg, _, err := b.config()
	if err != nil {
		return p, err
	}
	cl, err := b.cluster(ctx)
	if err != nil {
		return p, err
	}
	if err := cl.refreshCtx(ctx); err != nil {
		return p, err
	}
	nodes, err := cl.nodesCtx(ctx)
	if err != nil {
		return p, err
	}
	ix := cl.index()
	var wanted []string
	for _, h := range hosts {
		ct, ok, err := ix.Find(h)
		switch {
		case err != nil:
			p.Blockers = append(p.Blockers, sentence(err.Error())+" Remove the extra containers in Proxmox first.")
		case ok:
			p.Warnings = append(p.Warnings, fmt.Sprintf("%s is already deployed as container %s on %s (%s), so it's skipped.", h, ct.VMID, ct.Node, ct.Status))
		case !contains(wanted, h):
			wanted = append(wanted, h)
		}
	}
	if len(wanted) == 0 && len(p.Blockers) == 0 {
		p.Summary = "Nothing to deploy: every host you picked is already deployed."
		return p, nil
	}
	if node == "" {
		node = cl.entry()
	}
	online := false
	for _, n := range nodes {
		online = online || (n.Name == node && n.Online)
	}
	// headscale first: the others join the tailnet through it.
	var ordered []string
	for _, h := range wanted {
		if h == headscaleHost {
			ordered = append(ordered, h)
		}
	}
	for _, h := range wanted {
		if h != headscaleHost {
			ordered = append(ordered, h)
		}
	}
	p.Title = fmt.Sprintf("Deploy %s on %s", strings.Join(ordered, " "), node)
	p.Summary = "Creates and sets up a new container per host. Existing containers are never touched."
	if !online {
		p.Blockers = append(p.Blockers, fmt.Sprintf("%s is not an online node of this cluster. Pick another node.", node))
		return p, nil
	}

	// Non-secret checks for every host before asking for anything.
	src, err := decideRebuildSource(ctx, b.repo, ordered)
	if err != nil {
		return p, err
	}
	if w := unpushedWarning(src); w != "" {
		p.Warnings = append(p.Warnings, w)
	}
	if err := cl.ensureMasterCtx(ctx, node); err != nil {
		return p, err
	}
	if blocker, err := nodeChecks(ctx, cl, node); err != nil {
		return p, err
	} else if blocker != "" {
		p.Blockers = append(p.Blockers, blocker)
	}
	confs := map[string]ContainerConf{}
	needToken := false
	var buildSteps []state.PlanStep
	var uploads []string // base images missing on the node
	var imageSteps []state.PlanStep
	for _, h := range ordered {
		c, err := b.repo.LoadConf(h)
		if err != nil {
			return p, err
		}
		confs[h] = c
		if offline(c) {
			if err := requireCmds("nix", "nix-store", "tar"); err != nil {
				return p, err
			}
			buildSteps = append(buildSteps, offlineBuildStep(h))
		}
		bl, upload, err := preflight(ctx, b.repo, cl, cfg, node, h, c)
		if err != nil {
			return p, err
		}
		if upload != "" && !contains(uploads, c["TEMPLATE"]) {
			if err := requireCmds("nix"); err != nil {
				return p, err
			}
			uploads = append(uploads, c["TEMPLATE"])
			imageSteps = append(imageSteps, state.PlanStep{Target: node, Action: "Build the base image and upload it",
				Detail: "Built on this machine and copied to " + upload + " (about 270 MB). Later deploys reuse it."})
		}
		p.Blockers = append(p.Blockers, bl...)
		ts, err := b.repo.HostTemplates(h)
		if err != nil {
			return p, err
		}
		if len(ts) > 0 {
			needToken = true
		}
	}
	if needToken {
		p.NeedsRole = state.Viewer
		p.Steps = append(p.Steps, state.PlanStep{Target: "Proton Pass", Action: "Read the secrets of " + strings.Join(ordered, ", "),
			Detail: "Before anything is created, so a missing secret stops the deploy early."})
	}
	p.Steps = append(append(p.Steps, buildSteps...), imageSteps...)
	if joins := tailnetHosts(ordered, confs); len(joins) > 0 {
		when := "Before anything is created"
		if contains(ordered, headscaleHost) {
			when = "As soon as headscale runs, before the other hosts are created"
		}
		p.Steps = append(p.Steps, state.PlanStep{Target: "Tailnet", Action: "Get a single-use key for " + strings.Join(joins, ", "),
			Detail: when + ". If it can't be made on headscale, you are asked for one."})
	}
	for _, h := range ordered {
		p.Steps = append(p.Steps, deploySteps(b.repo, h, node, confs[h], src)...)
	}
	for _, h := range ordered {
		if confs[h]["TAILNET"] != "yes" && b.repo.tailnetOnly(h) {
			p.Warnings = append(p.Warnings, fmt.Sprintf("%s stays off the tailnet, but its service only listens there, so it will be unreachable.", h))
		}
	}
	if len(p.Blockers) > 0 {
		return p, nil
	}
	p.Run = b.runner(func(ctx context.Context) error {
		return b.runDeploy(ctx, cl, src, node, ordered, confs, needToken, uploads)
	})
	return p, nil
}

// tailnetHosts: the hosts that join the tailnet.
func tailnetHosts(hosts []string, confs map[string]ContainerConf) (out []string) {
	for _, h := range hosts {
		if confs[h]["TAILNET"] == "yes" {
			out = append(out, h)
		}
	}
	return out
}

// unpushedWarning: what the nightly upgrade would undo, or "".
func unpushedWarning(src rebuildSource) string {
	if len(src.unpushed) == 0 {
		return ""
	}
	return fmt.Sprintf("Not the same on %s: %s. The nightly upgrade undoes these changes until you push them to the default branch.", src.place, strings.Join(src.unpushed, ", "))
}

// rebuildSteps: how the container gets its configuration.
func rebuildSteps(h string, src rebuildSource) (steps []state.PlanStep) {
	if src.mode == "local" {
		steps = append(steps, state.PlanStep{Target: h, Action: "Copy this checkout into the container",
			Detail: "Because " + src.why + "."})
	}
	return append(steps, state.PlanStep{Target: h, Action: "nixos-rebuild switch", Detail: "Builds nixosConfigurations." + h + " from " + src.flakeBase + ". This can take a while."})
}

func deploySteps(r *Repo, h, node string, c ContainerConf, src rebuildSource) []state.PlanStep {
	create := state.PlanStep{Target: h, Action: fmt.Sprintf("Create the container: %s cores, %s MiB, %s GiB on %s", c["CORES"], c["MEMORY"], c["DISK"], c["STORAGE"]),
		Detail: fmt.Sprintf("On %s, from %s, unprivileged, and started right away.", node, c["TEMPLATE"])}
	for _, u := range nasUses(h, c) {
		ro := ""
		if u.ReadOnly {
			ro = ", read-only"
		}
		create.Detail += fmt.Sprintf(" The NAS folder %s appears at %s%s.", u.NodePath, u.Path, ro)
	}
	steps := []state.PlanStep{create}
	if ts, _ := r.HostTemplates(h); len(ts) > 0 {
		var files []string
		for _, t := range ts {
			files = append(files, t.Service+".env")
		}
		steps = append(steps, state.PlanStep{Target: h, Action: "Push secrets", Detail: "Copies " + strings.Join(files, ", ") + " to " + secretsDirInCT + ", readable by root only."})
	}
	if offline(c) {
		steps = append(steps, offlineSwitchStep(h))
	} else {
		steps = append(steps, rebuildSteps(h, src)...)
	}
	steps = append(steps,
		state.PlanStep{Target: h, Action: "Install the admin SSH key", Detail: "The deploy stops if this fails, because every SSH login would be refused."},
	)
	if c["TAILNET"] == "yes" {
		steps = append(steps, state.PlanStep{Target: h, Action: "Join the tailnet", Detail: "If this fails, you can join later."})
	}
	return steps
}

func (b *backend) runDeploy(ctx context.Context, cl *Cluster, src rebuildSource, node string, ordered []string, confs map[string]ContainerConf, needToken bool, uploads []string) error {
	logf("rebuild source: %s (%s)", src.mode, src.flakeBase)
	rs, err := newRenderSet()
	if err != nil {
		return err
	}
	defer rs.Close()
	if needToken {
		stepf("Reading the secrets from Proton Pass")
		if err := b.renderHosts(rs, ordered); err != nil {
			return err
		}
	} else {
		logf("the selected hosts have no secret templates, so no Proton Pass login is needed")
	}
	// The tailnet keys come before the hosts, so that nothing is asked after
	// a long build. Only headscale itself has to exist first (it is first).
	passes := map[string]tailnetPass{}
	defer func() {
		for _, tp := range passes {
			wipe(tp.key)
		}
	}()
	getPasses := func(hosts []string) error {
		for _, h := range tailnetHosts(hosts, confs) {
			if _, ok := passes[h]; ok {
				continue
			}
			stepf("Getting a tailnet key for %s", h)
			tp := getTailnetPass(cl, h, deployKeyTTL, b.savedHeadscaleURL)
			if errors.Is(tp.err, errCancelled) {
				return tp.err
			}
			if tp.err != nil {
				warnf("%s will not join the tailnet in this deploy: %v", h, tp.err)
			}
			passes[h] = tp
		}
		return nil
	}
	if ordered[0] != headscaleHost {
		if err := getPasses(ordered); err != nil {
			return err
		}
	}
	join := func(h, vmid string) error {
		if confs[h]["TAILNET"] != "yes" {
			logf("%s stays off the tailnet, as set", h)
			return nil
		}
		if err := getPasses([]string{h}); err != nil { // headscale itself
			return err
		}
		return joinTailnet(cl, vmid, tailnetName(h, confs[h]), false, passes[h])
	}
	systems, err := buildOffline(b.repo, cl, src, node, ordered, confs)
	if err != nil {
		return fmt.Errorf("%w. Nothing was created", err)
	}
	for _, volid := range uploads {
		if err := uploadBaseImage(b.repo, cl, node, volid); err != nil {
			return err
		}
	}
	for i, h := range ordered {
		if err := deployOne(b.repo, cl, rs, src, node, h, confs[h], systems[h], join); err != nil {
			return err
		}
		if i == 0 {
			if err := getPasses(ordered[1:]); err != nil {
				return err
			}
		}
	}
	logf("all done: %s", strings.Join(ordered, " "))
	return nil
}

// savedHeadscaleURL: the Headscale URL as Proton Pass has it, "" if it can't
// be read.
func (b *backend) savedHeadscaleURL() string {
	ts, err := b.repo.HostTemplates(headscaleHost)
	if err != nil {
		return ""
	}
	b.passMu.Lock()
	defer b.passMu.Unlock()
	p, err := b.session(state.Viewer)
	if err != nil {
		return ""
	}
	for _, t := range ts {
		for _, f := range t.Fields {
			if f.Name == headscaleURLVar {
				return p.readField(t.Vault, t.Item, f.Name)
			}
		}
	}
	return ""
}

// renderHosts renders every host's secrets with the current session.
func (b *backend) renderHosts(rs *renderSet, hosts []string) error {
	b.passMu.Lock()
	defer b.passMu.Unlock()
	p, err := b.session(state.Viewer)
	if err != nil {
		return err
	}
	for _, h := range hosts {
		if err := b.sessionEnded(p, p.renderHost(b.repo, rs, h)); err != nil {
			return err
		}
		if err := requireAdminRendered(rs, h); err != nil {
			return err
		}
		if h == caHost {
			if err := b.repo.checkCAKey(rs.file(h, caKeysSvc)); err != nil {
				return err
			}
		}
	}
	return nil
}

func deployOne(r *Repo, cl *Cluster, rs *renderSet, src rebuildSource, node, host string, c ContainerConf, system string, join func(host, vmid string) error) error {
	stepf("Deploying %s", host)
	// Check again right before creating: the plan may be minutes old.
	if err := cl.refresh(); err != nil {
		return err
	}
	if ct, ok, err := cl.find(host); err != nil {
		return err
	} else if ok {
		return fmt.Errorf("%s now exists as container %s on %s, so a second one was not created. Run this again to deploy the rest", host, ct.VMID, ct.Node)
	}
	out, err := cl.output(node, "pvesh get /cluster/nextid")
	if err != nil {
		return err
	}
	vmid, err := parseNextID(out)
	if err != nil {
		return err
	}
	createArgs := pctCreateArgs(vmid, host, c)
	nic, err := r.certNIC(host)
	if err != nil {
		return err
	}
	if nic != "" {
		createArgs = append(createArgs, "--net1", nic)
	}
	logf("%s: creating container %s on %s", host, vmid, node)
	if err := cl.run(node, shjoin(append([]string{"pct"}, createArgs...)...), cmdOpts{}); err != nil {
		if errors.Is(err, errCancelled) {
			return err
		}
		return fmt.Errorf("%s: pct create failed", host)
	}
	logf("%s: starting %s", host, vmid)
	if err := cl.run(node, shjoin("pct", "start", vmid), cmdOpts{}); err != nil {
		if errors.Is(err, errCancelled) {
			return err
		}
		return fmt.Errorf("%s: pct start %s failed", host, vmid)
	}
	if err := cl.refresh(); err != nil {
		return err
	}
	if err := waitRunning(cl, node, vmid); err != nil {
		return err
	}
	if err := waitReady(cl, vmid, c); err != nil {
		return err
	}

	// Secrets in place before any service starts for real.
	if err := pushSecrets(cl, rs, host, vmid); err != nil {
		return err
	}

	enter := cl.sshHint(node, true) + " pct enter " + vmid
	if err := switchCT(r, cl, src, host, vmid, c, system); err != nil {
		if errors.Is(err, errCancelled) {
			return err
		}
		return fmt.Errorf("%s: the rebuild failed. Container %s is left running so you can look around in it: run %s and then journalctl -xe. "+
			"To deploy it again after fixing the cause, remove the container first with %s pct destroy %s --purge", host, vmid, enter, cl.sshHint(node, false), vmid)
	}

	// The admin SSH key replaces NixOS's lockout check: a missing key is fatal.
	logf("%s: installing the admin SSH key", host)
	if err := installAdminSSH(cl, vmid); err != nil {
		return fmt.Errorf("%s: the admin SSH key is NOT installed, so every SSH login to it would be refused. "+
			"Container %s is left running, and pct enter still works: run %s, and journalctl -u %s says why (an empty value, or not a public key). "+
			"Correct ADMIN_SSH_KEY in Proton Pass (the Secrets tab of the dashboard, or nixlxc secrets fix common). "+
			"Then send the secrets again and join the tailnet (s and j on the Hosts tab, or nixlxc rotate %s and nixlxc join %s)", host, vmid, enter, adminSSHSvc, host, host)
	}

	// Join the tailnet. After the rebuild
	// on purpose: a failed join must never fail the deploy.
	if err := join(host, vmid); err != nil {
		if errors.Is(err, errCancelled) {
			return err
		}
		warnf("%s is deployed, but not on the tailnet: %v. To try again, press j on the Hosts tab, or run: nixlxc join %s", host, err, host)
	}
	logf("%s: done, container %s on %s", host, vmid, node)
	return nil
}

// --- line mode ------------------------------------------------------------------

// cmdDeploy: nixlxc deploy [--node N] host...; without a host, the dashboard.
func (a *App) cmdDeploy(args []string) error {
	node := ""
	var named []string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--node" && i+1 < len(args):
			node = args[i+1]
			i++
		case strings.HasPrefix(args[i], "--node="):
			node = strings.TrimPrefix(args[i], "--node=")
		case strings.HasPrefix(args[i], "-"):
			return usageErr("deploy [--node <node>] <host>...")
		default:
			named = append(named, args[i])
		}
	}
	if node != "" && !validNode(node) {
		return fmt.Errorf("invalid node name: %q", printable(node))
	}
	for _, h := range named {
		if err := a.repo.ValidateHost(h); err != nil {
			return err
		}
	}
	if len(named) == 0 {
		if !dashboardPossible() {
			return usageErr("deploy [--node <node>] <host>...")
		}
		return a.dashboard(tui.TabHosts)
	}
	if _, err := a.config(); err != nil {
		return err
	}
	p, err := a.b.PlanDeploy(context.Background(), named, node)
	if err != nil {
		return err
	}
	if p.Run == nil && len(p.Blockers) == 0 {
		for _, w := range p.Warnings {
			logf("%s", w)
		}
		logf("nothing to deploy")
		return nil
	}
	return a.runPlan(p, true)
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
