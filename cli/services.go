package main

// What runs in a container (its open ports), and changing a host's settings
// in container.conf: written, committed, and pushed when asked to.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/KleinDev0/NixOS/cli/state"
)

func tailnetName(host string, c ContainerConf) string {
	if n := c["TAILNET_NAME"]; n != "" {
		return n
	}
	return host
}

// --- open ports -----------------------------------------------------------------

// servicesScript prints what the container was built with (modules/
// host-conf.nix), a line per listening socket, and the systemd service behind
// each process. The description comes from the service itself.
const servicesScript = `tr -d '\n' </etc/nixlxc/host.json 2>/dev/null; echo
s=$(ss -Htulnp) || exit 1
printf '%s\n' "$s"
echo --units
printf '%s\n' "$s" | grep -o 'pid=[0-9]*' | sort -u | cut -d= -f2 | while read -r p; do
  u=$(sed -n 's#.*/\([^/]*\.service\).*#\1#p' "/proc/$p/cgroup" 2>/dev/null | head -n 1)
  [ -z "$u" ] || printf '%s\t%s\t%s\n' "$p" "$u" "$(systemctl show -p Description --value "$u" 2>/dev/null)"
done`

type fwPorts struct {
	TCP       []int                    `json:"tcp"`
	UDP       []int                    `json:"udp"`
	TCPRanges []struct{ From, To int } `json:"tcpRanges"`
	UDPRanges []struct{ From, To int } `json:"udpRanges"`
}

func (f fwPorts) has(proto string, port int) bool {
	ports, ranges := f.TCP, f.TCPRanges
	if proto == "udp" {
		ports, ranges = f.UDP, f.UDPRanges
	}
	for _, p := range ports {
		if p == port {
			return true
		}
	}
	for _, r := range ranges {
		if port >= r.From && port <= r.To {
			return true
		}
	}
	return false
}

var reSSUser = regexp.MustCompile(`\("([^"]*)",pid=([0-9]+)`)

// parseServices reads servicesScript's output.
func parseServices(host, out string) state.HostServices {
	hs := state.HostServices{Host: host}
	first, rest, _ := strings.Cut(out, "\n")
	var built struct {
		TailnetName string  `json:"tailnetName"`
		WebPort     string  `json:"webPort"`
		Everywhere  fwPorts `json:"everywhere"`
	}
	if json.Unmarshal([]byte(first), &built) == nil && built.TailnetName != "" {
		hs.Recorded, hs.TailnetName, hs.WebPort = true, printable(built.TailnetName), printable(built.WebPort)
	} else {
		built.Everywhere.TCP = []int{22} // every host's, see modules/ssh.nix
	}
	socks, units, _ := strings.Cut(rest, "--units\n")
	type unit struct{ name, what string }
	byPID := map[string]unit{}
	for _, l := range strings.Split(units, "\n") {
		if f := strings.SplitN(l, "\t", 3); len(f) == 3 {
			byPID[f[0]] = unit{printable(f[1]), printable(f[2])}
		}
	}
	type key struct {
		proto   string
		port    int
		process string
	}
	seen := map[key]int{}
	for _, l := range strings.Split(socks, "\n") {
		f := strings.Fields(l)
		if len(f) < 6 || (f[0] != "tcp" && f[0] != "udp") {
			continue
		}
		i := strings.LastIndex(f[4], ":")
		if i < 0 {
			continue
		}
		port, err := strconv.Atoi(f[4][i+1:])
		if err != nil {
			continue
		}
		addr, _, _ := strings.Cut(strings.Trim(f[4][:i], "[]"), "%")
		p := state.OpenPort{Proto: f[0], Port: port}
		if m := reSSUser.FindStringSubmatch(l); m != nil {
			p.Process = printable(m[1])
			p.Unit, p.What = byPID[m[2]].name, byPID[m[2]].what
		}
		// Tailscale lets everything from the tailnet in before the
		// container's firewall sees it; the firewall decides about the rest.
		switch {
		case strings.HasPrefix(addr, "127.") || addr == "::1" || strings.HasPrefix(addr, "::ffff:127."):
			p.Reach = state.ReachInside
		case built.Everywhere.has(p.Proto, port):
			p.Reach = state.ReachEverywhere
		default:
			p.Reach = state.ReachTailnet
		}
		k := key{p.Proto, port, p.Process}
		if at, ok := seen[k]; ok { // IPv4 and IPv6 of the same thing
			hs.Ports[at].Reach = max(hs.Ports[at].Reach, p.Reach)
			continue
		}
		seen[k] = len(hs.Ports)
		hs.Ports = append(hs.Ports, p)
	}
	sort.SliceStable(hs.Ports, func(i, j int) bool {
		a, b := hs.Ports[i], hs.Ports[j]
		if (a.Reach == state.ReachInside) != (b.Reach == state.ReachInside) {
			return b.Reach == state.ReachInside
		}
		if a.Proto != b.Proto {
			return a.Proto == "tcp"
		}
		return a.Port < b.Port
	})
	return hs
}

func (b *backend) Services(ctx context.Context, host string) (state.HostServices, error) {
	res := state.HostServices{Host: host}
	if err := b.repo.ValidateHost(host); err != nil {
		return res, err
	}
	cl, err := b.cluster(ctx)
	if err != nil {
		return res, err
	}
	if err := cl.refreshCtx(ctx); err != nil {
		return res, err
	}
	ct, ok, err := cl.index().Find(host)
	if err != nil {
		return res, err
	}
	if !ok || ct.Status != "running" {
		return res, fmt.Errorf("%s has no running container", host)
	}
	out, err := cl.outputCtx(ctx, ct.Node, ctCommand(ct.VMID, servicesScript))
	if err != nil {
		var ln *state.LoginNeeded
		if errors.Is(err, errCancelled) || errors.As(err, &ln) {
			return res, err
		}
		return res, errors.New("the open ports could not be read")
	}
	return parseServices(host, string(out)), nil
}

// --- a host's settings ------------------------------------------------------------

func checkHostSettings(s state.HostSettings) (errs []state.FieldError) {
	if !confValid["TAILNET_NAME"].MatchString(s.TailnetName) {
		errs = append(errs, state.FieldError{Field: state.FieldTailnetName, Message: "Use lower-case letters, digits and dashes, without dots, for example music."})
	}
	if p, _ := strconv.Atoi(s.WebPort); !confValid["WEB_PORT"].MatchString(s.WebPort) || p > 65535 || p == 80 {
		errs = append(errs, state.FieldError{Field: state.FieldWebPort, Message: "Use the port the service listens on, from 1 to 65535 and not 80 itself, or leave it empty."})
	}
	return errs
}

func (b *backend) SaveHost(ctx context.Context, host string, s state.HostSettings, push bool) (state.HostSaved, []state.FieldError, error) {
	var res state.HostSaved
	r := b.repo
	old, err := r.LoadConf(host)
	if err == nil {
		err = r.ValidateHost(host)
	}
	if err != nil {
		return res, nil, err
	}
	if s.TailnetName == host {
		s.TailnetName = ""
	}
	if offline(old) && (s.Tailnet || s.TailnetName != "" || s.WebPort != "") {
		return res, nil, fmt.Errorf("%s has no internet, so it can't be on the tailnet. Nothing was changed", host)
	}
	if errs := checkHostSettings(s); len(errs) > 0 {
		return res, errs, nil
	}
	tailnet := "no"
	if s.Tailnet {
		tailnet = "yes"
	}
	p := filepath.Join(r.Root, "hosts", host, "container.conf")
	data, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return res, nil, err
	}
	text := string(data)
	var what []string
	set := func(key, val, comment, msg string) {
		if old[key] != val {
			text = setConf(text, key, val, comment)
			what = append(what, msg)
		}
	}
	join := "leave the tailnet"
	if s.Tailnet {
		join = "join the tailnet"
	}
	set("TAILNET", tailnet, "Join the tailnet (yes or no; nixlxc: t on the Hosts tab).", join)
	set("TAILNET_NAME", s.TailnetName, "The name on the tailnet, empty for the host's own (nixlxc: e on the Hosts tab).", "tailnet name "+tailnetName(host, ContainerConf{"TAILNET_NAME": s.TailnetName}))
	web := "port 80 leads nowhere"
	if s.WebPort != "" {
		web = "port 80 leads to " + s.WebPort
	}
	set("WEB_PORT", s.WebPort, "Port 80 on the tailnet leads to this port, empty for nowhere (nixlxc: e on the Hosts tab).", web)
	if len(what) > 0 {
		if _, err := parseContainerConf(strings.NewReader(text), r.rel(p)); err != nil {
			return res, nil, err
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			return res, nil, err
		}
		res.Changed = true
		if res.Problem = r.commitFiles(ctx, host+": "+strings.Join(what, ", "), r.rel(p)); res.Problem != "" {
			return res, nil, nil
		}
		res.Committed = true
	}
	if push {
		if res.Problem = r.push(ctx); res.Problem == "" {
			res.Pushed = true
		}
	}
	return res, nil, nil
}

// noReply: the only kind of address that may end up in this public repo.
const noReply = "@users.noreply.github.com"

func (r *Repo) git(ctx context.Context, args ...string) (string, error) {
	return r.gitEnv(ctx, nil, args...)
}

func (r *Repo) gitEnv(ctx context.Context, env []string, args ...string) (string, error) {
	var out, e bytes.Buffer
	err := runCmd("git", args, cmdOpts{ctx: ctx, dir: r.Root, stdout: &out, stderr: &e, env: append(append(scrubbedEnv(), "GIT_TERMINAL_PROMPT=0"), env...)})
	if err != nil && !errors.Is(err, errCancelled) {
		err = errors.New(lastLine(e.String()))
	}
	return strings.TrimSpace(out.String()), err
}

// commitFiles commits those files and nothing else that may be staged. It
// returns what went wrong, or "".
func (r *Repo) commitFiles(ctx context.Context, msg string, files ...string) string {
	for _, v := range []string{"GIT_AUTHOR_IDENT", "GIT_COMMITTER_IDENT"} {
		id, err := r.git(ctx, "var", v)
		if err != nil || !strings.Contains(id, noReply+">") {
			return "Saved but not committed: git has no GitHub no-reply address here. Set user.email for this repo first."
		}
	}
	if _, err := r.git(ctx, append([]string{"add", "--"}, files...)...); err != nil {
		return "It is saved but not committed: " + err.Error()
	}
	if _, err := r.git(ctx, append([]string{"commit", "--quiet", "--only", "-m", msg, "--"}, files...)...); err != nil {
		return "It is saved but not committed: " + err.Error()
	}
	return ""
}

// push pushes the current branch, after checking that no commit in it
// carries another address than a no-reply one.
func (r *Repo) push(ctx context.Context) string {
	branch, err := r.git(ctx, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return "Not pushed: no branch is checked out."
	}
	ids, err := r.git(ctx, "log", "--format=%ae%n%ce", "HEAD", "--not", "--remotes=origin")
	if err != nil {
		return "Not pushed: " + err.Error()
	}
	for _, id := range strings.Fields(ids) {
		if !strings.HasSuffix(id, noReply) {
			return "Not pushed: a commit on " + branch + " carries an email address that is not a GitHub no-reply one."
		}
	}
	if _, err := r.git(ctx, "push", "--quiet", "origin", "HEAD:refs/heads/"+branch); err != nil {
		return "Not pushed: " + err.Error()
	}
	return ""
}

// --- a backup before an update ------------------------------------------------------

// Proxmox can't snapshot a container that has a folder of the node mounted
// (the NAS ones are), so an update makes a normal Proxmox backup instead.
// vzdump leaves those folders out and doesn't stop the container.

const (
	backupNote  = "nixlxc: before an update"
	backupsKept = 3
)

type backupStore struct {
	name string
	free int64 // bytes
}

// findBackupStore: the active storage on the node that takes backups and has
// the most room, or nil.
func findBackupStore(ctx context.Context, cl *Cluster, node string) (*backupStore, error) {
	out, err := cl.outputCtx(ctx, node, shjoin("pvesm", "status", "--content", "backup"))
	if err != nil {
		var ln *state.LoginNeeded
		if errors.Is(err, errCancelled) || errors.As(err, &ln) {
			return nil, err
		}
		return nil, nil
	}
	return parseBackupStores(string(out)), nil
}

// parseBackupStores reads `pvesm status`: Name Type Status Total Used
// Available %, sizes in KiB.
func parseBackupStores(out string) *backupStore {
	var best *backupStore
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) < 6 || f[2] != "active" {
			continue
		}
		free, err := strconv.ParseInt(f[5], 10, 64)
		if err != nil {
			continue
		}
		if best == nil || free*1024 > best.free {
			best = &backupStore{name: f[0], free: free * 1024}
		}
	}
	return best
}

func backupCT(cl *Cluster, st *backupStore, node, vmid string) error {
	if err := cl.run(node, shjoin("vzdump", vmid, "--storage", st.name, "--mode", "snapshot", "--compress", "zstd", "--notes-template", backupNote), cmdOpts{stdout: rawOut()}); err != nil {
		return err
	}
	out, err := cl.output(node, shjoin("pvesh", "get", "/nodes/"+node+"/storage/"+st.name+"/content", "--content", "backup", "--vmid", vmid, "--output-format", "json"))
	if err != nil {
		warnf("the older backups could not be listed, so none was removed")
		return nil
	}
	for _, id := range oldBackups(out) {
		if err := cl.run(node, shjoin("pvesm", "free", id), cmdOpts{stdout: io.Discard}); err != nil {
			warnf("the older backup %s could not be removed", id)
		}
	}
	return nil
}

// oldBackups: the backups nixlxc made itself, beyond the newest few. Others,
// and protected ones, are never touched.
func oldBackups(out []byte) (ids []string) {
	var all []struct {
		VolID     string          `json:"volid"`
		CTime     int64           `json:"ctime"`
		Notes     string          `json:"notes"`
		Protected json.RawMessage `json:"protected"`
	}
	if json.Unmarshal(out, &all) != nil {
		return nil
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].CTime > all[j].CTime })
	n := 0
	for _, x := range all {
		prot := strings.Trim(string(x.Protected), `"`)
		if strings.TrimSpace(x.Notes) != backupNote || prot == "1" || prot == "true" {
			continue
		}
		if n++; n > backupsKept {
			ids = append(ids, x.VolID)
		}
	}
	return ids
}
