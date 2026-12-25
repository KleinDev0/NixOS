package main

// Create NixOS LXC containers, give them their secrets and switch each to
// nixosConfigurations.<host>. Port of deploy-lxc.sh.
//
// Order matters: every selected host's secrets are rendered BEFORE anything
// is created (one token prompt), so a bad token or reference stops the run
// with nothing half-made. headscale goes first. The tailnet join comes last
// per host and only warns on failure.

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

type rebuildSource struct {
	mode      string // "github" or "local"
	flakeBase string
}

// decideRebuildSource: public repo -> github:<owner>/<repo>/<HEAD> (HEAD
// must be pushed); otherwise a `git archive HEAD` of this checkout is
// streamed into the container and built from path:.
func decideRebuildSource(r *Repo) (rebuildSource, error) {
	if err := requireCmds("git"); err != nil {
		return rebuildSource{}, err
	}
	git := func(o cmdOpts, args ...string) error {
		o.dir = r.Root
		return runCmd("git", args, o)
	}
	var out bytes.Buffer
	if err := git(cmdOpts{stdout: &out}, "rev-parse", "HEAD"); err != nil {
		return rebuildSource{}, fmt.Errorf("git rev-parse HEAD failed in %s", r.Root)
	}
	rev := strings.TrimSpace(out.String())
	out.Reset()
	if err := git(cmdOpts{stdout: &out}, "status", "--porcelain"); err != nil {
		return rebuildSource{}, fmt.Errorf("git status failed in %s", r.Root)
	}
	if strings.TrimSpace(out.String()) != "" {
		return rebuildSource{}, fmt.Errorf("uncommitted changes in %s. Commit them, or stash to deploy HEAD", r.Root)
	}
	// Anonymous probe: succeeds only if the repo is public. No credentials.
	env := append(scrubbedEnv(), "GIT_TERMINAL_PROMPT=0")
	probe := git(cmdOpts{env: env, stderr: io.Discard}, "-c", "credential.helper=", "ls-remote", "--exit-code",
		"https://github.com/"+githubRepo+".git", "HEAD")
	var src rebuildSource
	if probe == nil {
		if err := git(cmdOpts{}, "fetch", "--quiet", "origin"); err != nil {
			return rebuildSource{}, fmt.Errorf("git fetch failed")
		}
		out.Reset()
		_ = git(cmdOpts{stdout: &out}, "branch", "-r", "--contains", rev)
		if strings.TrimSpace(out.String()) == "" {
			return rebuildSource{}, fmt.Errorf("commit %s is not on GitHub yet. Push it first", rev)
		}
		src = rebuildSource{"github", "github:" + githubRepo + "/" + rev}
	} else {
		src = rebuildSource{"local", "path:/root/nixos-configs"}
	}
	logf("rebuild source: %s (%s)", src.mode, src.flakeBase)
	return src, nil
}

// pushCheckout streams `git archive HEAD` (tracked files only, no .git, no
// credentials) into the container and unpacks it at /root/nixos-configs.
func (a *App) pushCheckout(cl *Cluster, vmid string) error {
	node, err := cl.nodeOf(vmid)
	if err != nil {
		return err
	}
	var tar bytes.Buffer
	if err := runCmd("git", []string{"archive", "--format=tar", "HEAD"}, cmdOpts{stdout: &tar, dir: a.repo.Root}); err != nil {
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
// or created: the template volume and the host's NAS mounts (with marker).
func (a *App) preflight(cl *Cluster, node, host string, c ContainerConf) error {
	if err := cl.run(node, shjoin("pvesm", "path", c["TEMPLATE"]), cmdOpts{stderr: io.Discard}); err != nil {
		if _, ok := err.(interface{ ExitCode() int }); !ok {
			return err
		}
		return fmt.Errorf("%s: template not found on %s: %s (see docs/deploy.md, 'Build the template and upload it')", host, node, c["TEMPLATE"])
	}
	for _, src := range c.NASSources() {
		script := `mountpoint -q "$1" || exit 3; test -e "$1/$2" || exit 4`
		err := cl.run(node, shjoin("bash", "-c", script, "nixlxc-nas", src, nasMarker), cmdOpts{})
		if ee, ok := err.(interface{ ExitCode() int }); ok {
			switch ee.ExitCode() {
			case 3:
				return fmt.Errorf("%s: %s is not mounted on %s. Run `nixlxc nas` (see docs/deploy.md)", host, src, node)
			case 4:
				return fmt.Errorf("%s: %s is mounted on %s but has no %s marker (or root can't see it). Check the NFS share's Mapall User/Group (docs/deploy.md), then create it on the NAS once if missing: touch <dataset>/%s", host, src, node, nasMarker, nasMarker)
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// nodeChecks: what the target node itself needs.
func nodeChecks(cl *Cluster, node string) error {
	script := `for c in pct pvesh pvesm mountpoint; do command -v "$c" >/dev/null || { echo "missing: $c" >&2; exit 3; }; done
test -e /dev/net/tun || { echo "/dev/net/tun missing" >&2; exit 4; }`
	if err := cl.run(node, shjoin("bash", "-c", script), cmdOpts{}); err != nil {
		return fmt.Errorf("%s is not ready for containers (see the message above): %w", node, err)
	}
	return nil
}

func (a *App) waitRunning(cl *Cluster, node, vmid string) error {
	for i := 0; i < 30; i++ {
		out, err := cl.output(node, shjoin("pct", "status", vmid))
		if err == nil && strings.Contains(string(out), "status: running") {
			return nil
		}
		sleep(2 * time.Second)
	}
	return fmt.Errorf("container %s did not reach 'running'", vmid)
}

func (a *App) waitDNS(cl *Cluster, vmid string) error {
	logf("waiting for network and DNS inside %s", vmid)
	for i := 0; i < 60; i++ {
		if cl.ctExec(vmid, "getent hosts github.com && getent hosts cache.nixos.org", cmdOpts{stderr: io.Discard}) == nil {
			return nil
		}
		sleep(3 * time.Second)
	}
	return fmt.Errorf("no working DNS inside container %s after 3 minutes (check bridge/VLAN/DHCP)", vmid)
}

// pushSecrets: the host's rendered files into /var/lib/secrets (0600, root).
func (a *App) pushSecrets(cl *Cluster, p *PassSession, host, vmid string) error {
	svcs := p.rendered[host]
	if len(svcs) == 0 {
		return nil
	}
	// pct push needs the target directory to exist.
	if err := cl.ctExec(vmid, shjoin("install", "-d", "-m", "0700", "-o", "root", "-g", "root", secretsDirInCT), cmdOpts{}); err != nil {
		return fmt.Errorf("%s: creating %s in the container failed", host, secretsDirInCT)
	}
	for _, svc := range svcs {
		logf("%s: pushing %s.env", host, svc)
		f, err := os.Open(p.renderedFile(host, svc))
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
	keyFileInCT     = secretsDirInCT + "/tailscale-authkey"
	headscaleEnvCT  = secretsDirInCT + "/headscale.env"
	headscaleURLVar = "HEADSCALE_SERVER_URL"
)

func requireAdminRendered(p *PassSession, host string) error {
	for _, s := range p.rendered[host] {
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

// --- the command --------------------------------------------------------------

func (a *App) statusLine(cl *Cluster, host string) (string, bool, error) {
	ct, ok, err := cl.find(host)
	if err != nil || !ok {
		return "", ok, err
	}
	return fmt.Sprintf("deployed as container %s on %s (%s)", ct.VMID, ct.Node, ct.Status), true, nil
}

// chooseHostsToDeploy: every deployable host and its status across the
// cluster. Deployed hosts can't be picked.
func (a *App) chooseHostsToDeploy(cl *Cluster) ([]string, error) {
	hosts, err := a.repo.Hosts()
	if err != nil {
		return nil, err
	}
	if len(hosts) == 0 {
		return nil, fmt.Errorf("no hosts in %s/hosts", a.repo.Root)
	}
	var items []item
	open := 0
	for _, h := range hosts {
		st, deployed, err := a.statusLine(cl, h)
		if err != nil {
			return nil, err
		}
		if !deployed {
			st = "not deployed"
			open++
		}
		items = append(items, item{label: h, detail: st, disabled: deployed})
	}
	if open == 0 {
		printList(items)
		logf("everything is already deployed, so there's nothing to do")
		return nil, nil
	}
	sel, err := pickMany("Which hosts would you like to deploy? (Hosts that are already deployed can't be picked.)", items)
	if err != nil || sel == nil {
		return nil, err
	}
	var out []string
	for _, i := range sel {
		out = append(out, hosts[i])
	}
	return out, nil
}

func (a *App) chooseNode(cl *Cluster, nodes []Node) (string, error) {
	var items []item
	var names []string
	for _, n := range nodes {
		d := "online"
		if !n.Online {
			d = "offline"
		}
		if n.Name == cl.entryNode {
			d += ", your entry node"
		}
		items = append(items, item{label: n.Name, detail: d, disabled: !n.Online})
		names = append(names, n.Name)
	}
	if len(names) == 1 {
		return names[0], nil
	}
	fmt.Fprintf(os.Stderr, "\n  You can migrate containers later, so this only decides where they start out.\n")
	i, err := pickOne("Which node should the containers be created on?", items, "use "+cl.entryNode)
	if err != nil {
		return "", err
	}
	if i < 0 {
		return cl.entryNode, nil
	}
	return names[i], nil
}

// cmdDeploy: nixlxc deploy [--node N] [host...]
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
			return usageErr("deploy [--node <node>] [host...]")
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
	cl, err := a.cluster()
	if err != nil {
		return err
	}
	if err := cl.refresh(); err != nil {
		return err
	}
	nodes, err := cl.nodes()
	if err != nil {
		return err
	}

	var wanted []string
	if len(named) == 0 {
		if !isTerminal() {
			return usageErr("deploy [--node <node>] <host...>   (no terminal for the menu)")
		}
		wanted, err = a.chooseHostsToDeploy(cl)
		if err != nil || len(wanted) == 0 {
			return err
		}
		if node == "" {
			if node, err = a.chooseNode(cl, nodes); err != nil {
				return err
			}
		}
	} else {
		for _, h := range named {
			st, deployed, err := a.statusLine(cl, h)
			if err != nil {
				return err
			}
			if deployed {
				logf("%s is already %s, so it's skipped", h, st)
				continue
			}
			if !contains(wanted, h) {
				wanted = append(wanted, h)
			}
		}
		if len(wanted) == 0 {
			logf("nothing to deploy")
			return nil
		}
	}
	if node == "" {
		node = cl.entryNode
	}
	online := false
	for _, n := range nodes {
		if n.Name == node && n.Online {
			online = true
		}
	}
	if !online {
		return fmt.Errorf("node %s is not an online node of this cluster", node)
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

	// Non-secret checks for every host before asking for anything.
	src, err := decideRebuildSource(a.repo)
	if err != nil {
		return err
	}
	if err := nodeChecks(cl, node); err != nil {
		return err
	}
	confs := map[string]ContainerConf{}
	needToken := false
	for _, h := range ordered {
		c, err := a.repo.LoadConf(h)
		if err != nil {
			return err
		}
		confs[h] = c
		if err := a.preflight(cl, node, h, c); err != nil {
			return err
		}
		ts, err := a.repo.HostTemplates(h)
		if err != nil {
			return err
		}
		if len(ts) > 0 {
			needToken = true
		}
	}

	fmt.Fprintf(os.Stderr, "\n  Everything checks out. This is what will be created on %s:\n\n", node)
	for _, h := range ordered {
		c := confs[h]
		fmt.Fprintf(os.Stderr, "    %-12s %s cores, %s MiB RAM, %s GiB disk on %s", h, c["CORES"], c["MEMORY"], c["DISK"], c["STORAGE"])
		if s := c.NASSources(); len(s) > 0 {
			fmt.Fprintf(os.Stderr, ", NAS: %s", strings.Join(s, " "))
		}
		fmt.Fprintln(os.Stderr)
	}
	fmt.Fprintln(os.Stderr)
	if !confirm(fmt.Sprintf("  Deploy %s on %s?", strings.Join(ordered, " "), node)) {
		logf("cancelled")
		return nil
	}

	// Secrets for every host first: a bad token or reference stops here with
	// nothing created.
	var p *PassSession
	if needToken {
		p, err = passLogin("viewer")
		if err != nil {
			return err
		}
		defer p.Close()
		for _, h := range ordered {
			if err := p.renderHost(a.repo, h); err != nil {
				return err
			}
			if err := requireAdminRendered(p, h); err != nil {
				return err
			}
		}
	} else {
		logf("the selected hosts have no secret templates, so no Proton Pass login is needed")
		p = &PassSession{rendered: map[string][]string{}}
	}

	for _, h := range ordered {
		if err := a.deployOne(cl, p, src, node, h, confs[h]); err != nil {
			return err
		}
	}
	logf("all done: %s", strings.Join(ordered, " "))
	return nil
}

func (a *App) deployOne(cl *Cluster, p *PassSession, src rebuildSource, node, host string, c ContainerConf) error {
	// Check again right before creating: the menu's check may be minutes old.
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
	logf("%s: creating container %s on %s", host, vmid, node)
	if err := cl.run(node, shjoin(append([]string{"pct"}, pctCreateArgs(vmid, host, c)...)...), cmdOpts{}); err != nil {
		return fmt.Errorf("%s: pct create failed", host)
	}
	logf("%s: starting %s", host, vmid)
	if err := cl.run(node, shjoin("pct", "start", vmid), cmdOpts{}); err != nil {
		return fmt.Errorf("%s: pct start %s failed", host, vmid)
	}
	if err := cl.refresh(); err != nil {
		return err
	}
	if err := a.waitRunning(cl, node, vmid); err != nil {
		return err
	}
	if err := a.waitDNS(cl, vmid); err != nil {
		return err
	}

	// Secrets in place before any service starts for real.
	if err := a.pushSecrets(cl, p, host, vmid); err != nil {
		return err
	}

	enter := cl.sshHint(node, true) + " pct enter " + vmid
	if src.mode == "local" {
		if err := a.pushCheckout(cl, vmid); err != nil {
			return err
		}
	}
	ref := src.flakeBase + "#" + host
	logf("%s: nixos-rebuild switch --flake %s (this can take a while)", host, ref)
	if err := cl.ctExec(vmid, "nixos-rebuild switch --flake "+shq(ref), cmdOpts{stdout: os.Stderr}); err != nil {
		return fmt.Errorf("%s: rebuild failed. Container %s is left running so you can inspect it:\n"+
			"    %s                    # look around (journalctl -xe)\n"+
			"    %s pct destroy %s --purge   # then deploy it again", host, vmid, enter, cl.sshHint(node, false), vmid)
	}

	// The admin SSH key replaces NixOS's lockout check: a missing key is fatal.
	logf("%s: installing the admin SSH key", host)
	if err := installAdminSSH(cl, vmid); err != nil {
		return fmt.Errorf("%s: the admin SSH key is NOT installed, so every SSH login would be refused.\n"+
			"    Container %s is left running (pct enter still works):\n"+
			"    %s; journalctl -u %s   # why (empty value, or not a public key?)\n"+
			"    nixlxc secrets fix common      # correct ADMIN_SSH_KEY in Proton Pass\n"+
			"    nixlxc rotate %s && nixlxc join %s", host, vmid, enter, adminSSHSvc, host, host)
	}

	// Join the tailnet with a freshly minted single-use key. After the rebuild
	// on purpose: a failed join must never fail the deploy.
	if err := joinTailnet(cl, vmid, false); err != nil {
		warnf("%s is deployed but NOT on the tailnet yet (%v). When Headscale is reachable, run:", host, err)
		logf("    nixlxc join %s", host)
	}
	logf("%s: done, container %s on %s", host, vmid, node)
	return nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
