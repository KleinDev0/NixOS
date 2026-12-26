package main

// Proxmox over root SSH from the dev box. One entry node is configured; the
// others are reached through it. Nothing is installed on Proxmox. Logging in
// is left to ssh: a key if one works, otherwise ssh asks for the root
// password on the terminal. Host keys are checked as usual: an unknown key is
// a question from ssh (or an error without a terminal), never silently
// accepted.
//
// Under the full-screen UI nothing may prompt on the screen, so reads open
// control masters with BatchMode: a key login works silently, and a login
// that would have to ask is reported as a *state.LoginNeeded. Only when the
// user asks (Backend.Connect) is ssh given the terminal, through
// Frontend.RunInTerminal, to ask for the password or about the host key
// itself. The password never passes through nixlxc either way.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KleinDev0/NixOS/cli/state"
)

type CT struct {
	VMID   string
	Name   string
	Node   string
	Status string
}

type Index struct {
	byName map[string][]CT
	byID   map[string]CT
}

// parseResources builds the container index from
// `pvesh get /cluster/resources --type vm --output-format json`.
// Only LXC entries count. VMIDs and node names are validated.
func parseResources(data []byte) (*Index, error) {
	var raw []map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("unexpected pvesh /cluster/resources output: %w", err)
	}
	ix := &Index{byName: map[string][]CT{}, byID: map[string]CT{}}
	for _, r := range raw {
		if jsonString(r["type"]) != "lxc" {
			continue
		}
		ct := CT{
			VMID:   jsonScalar(r["vmid"]),
			Name:   jsonString(r["name"]),
			Node:   jsonString(r["node"]),
			Status: jsonString(r["status"]),
		}
		if !validVMID(ct.VMID) {
			return nil, fmt.Errorf("pvesh returned an unexpected vmid: %q", printable(ct.VMID))
		}
		if !validNode(ct.Node) {
			return nil, fmt.Errorf("pvesh returned an unexpected node name for %s: %q", ct.VMID, printable(ct.Node))
		}
		ct.Status = printable(ct.Status)
		if ct.Status == "" {
			ct.Status = "unknown"
		}
		ix.byID[ct.VMID] = ct
		if ct.Name != "" {
			ix.byName[ct.Name] = append(ix.byName[ct.Name], ct)
		}
	}
	return ix, nil
}

// Find: the container with that name anywhere in the cluster. More than one
// is an error.
func (ix *Index) Find(name string) (CT, bool, error) {
	cts := ix.byName[name]
	switch len(cts) {
	case 0:
		return CT{}, false, nil
	case 1:
		return cts[0], true, nil
	}
	var ids []string
	for _, c := range cts {
		ids = append(ids, c.VMID+" on "+c.Node)
	}
	sort.Strings(ids)
	return CT{}, false, fmt.Errorf("more than one container named '%s' in the cluster: %s", name, strings.Join(ids, ", "))
}

type Node struct {
	Name   string
	Online bool
}

// parseNodes reads `pvesh get /nodes --output-format json`.
func parseNodes(data []byte) ([]Node, error) {
	var raw []map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("unexpected pvesh /nodes output: %w", err)
	}
	var out []Node
	for _, r := range raw {
		n := jsonString(r["node"])
		if !validNode(n) {
			return nil, fmt.Errorf("pvesh returned an unexpected node name: %q", printable(n))
		}
		out = append(out, Node{Name: n, Online: jsonString(r["status"]) == "online"})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func jsonString(r json.RawMessage) string {
	var s string
	if json.Unmarshal(r, &s) == nil {
		return s
	}
	return ""
}

// jsonScalar: a string or a number, as text.
func jsonScalar(r json.RawMessage) string {
	if s := jsonString(r); s != "" {
		return s
	}
	var n json.Number
	if json.Unmarshal(r, &n) == nil {
		return n.String()
	}
	return ""
}

// parseNextID reads `pvesh get /cluster/nextid` (plain text, maybe quoted).
func parseNextID(out []byte) (string, error) {
	s := strings.Trim(strings.TrimSpace(string(out)), `"`)
	if !validVMID(s) {
		return "", fmt.Errorf("unexpected reply from pvesh get /cluster/nextid: %q", printable(s))
	}
	return s, nil
}

// --- SSH --------------------------------------------------------------------

// Cluster is safe for concurrent use: the UI reads several things at once.
type Cluster struct {
	cfg *Config
	// interactive: a terminal is there for ssh to ask on (line mode). When
	// false, control masters are opened with BatchMode and a login that would
	// have to ask something is reported as a *state.LoginNeeded instead.
	interactive bool

	masterMu sync.Mutex // one control master is opened at a time

	mu        sync.Mutex // guards the fields below
	entryNode string
	// masters: destinations with a control master, and when it last answered.
	masters map[string]time.Time
	// refused: logins that would have had to ask something, and when. They are
	// not tried again for a while: a few refused logins in a row and the
	// server blocks this machine (OpenSSH's PerSourcePenalties).
	refused map[string]refusal
	idx     *Index
}

type refusal struct {
	at  time.Time
	err *state.LoginNeeded
}

// refusedFor: how long a refused login counts for later reads.
const refusedFor = time.Minute

// A control master ends by itself after persistFor without use, and when the
// connection breaks (a laptop that slept). One that answered within
// masterTrust is not asked again.
const (
	persistFor  = "10m"
	masterTrust = 20 * time.Second
	aliveEvery  = 4 * time.Minute
)

func newCluster(cfg *Config, interactive bool) *Cluster {
	return &Cluster{cfg: cfg, interactive: interactive, masters: map[string]time.Time{}, refused: map[string]refusal{}}
}

// connect makes sure the entry node's master is up and its name is known.
func (c *Cluster) connect(ctx context.Context) error {
	if c.entry() != "" && c.hasMaster(c.masterKey("")) {
		return nil
	}
	out, err := c.outputCtx(ctx, "", "hostname -s")
	if err != nil {
		return err
	}
	n := strings.TrimSpace(string(out))
	if !validNode(n) {
		return fmt.Errorf("root@%s reported an unexpected node name: %q", c.cfg.PVEHost, printable(n))
	}
	c.mu.Lock()
	c.entryNode = n
	c.mu.Unlock()
	return nil
}

// entry: the entry node's cluster name ("" until connected).
func (c *Cluster) entry() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.entryNode
}

func (c *Cluster) isEntry(node string) bool { return node == "" || node == c.entry() }

// dest: SSH options that pick the destination, as a user would type them.
// "" or the entry node's name means the entry node itself.
func (c *Cluster) dest(node string) []string {
	if c.isEntry(node) {
		return []string{"root@" + c.cfg.PVEHost}
	}
	return []string{"-J", "root@" + c.cfg.PVEHost, "root@" + node}
}

func (c *Cluster) masterKey(node string) string { return strings.Join(c.dest(node), " ") }

func (c *Cluster) hasMaster(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.masters[key].IsZero()
}

// masterAnswers: the node's control master still runs. Without this check a
// master that ended would leave every later command trying to log in by itself,
// which a password login refuses each time.
func (c *Cluster) masterAnswers(ctx context.Context, node, key string) bool {
	c.mu.Lock()
	at := c.masters[key]
	c.mu.Unlock()
	if at.IsZero() {
		return false
	}
	if time.Since(at) < masterTrust {
		return true
	}
	cp, err := c.controlPath()
	if err != nil {
		return false
	}
	args := append(append(baseSSHOpts(cp), "-O", "check"), c.connArgs(node, cp)...)
	err = runCmd("ssh", args, cmdOpts{ctx: ctx, stderr: io.Discard})
	if errors.Is(err, state.ErrCancelled) {
		return true // the caller finds out by itself
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		delete(c.masters, key)
		return false
	}
	c.masters[key] = time.Now()
	return true
}

// keepAlive uses the node's connection now and then until stop is called, so
// that it survives long work on this machine (a build). It never logs in.
func (c *Cluster) keepAlive(node string) (stop func()) {
	parent := opCtx()
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	go func() {
		t := time.NewTicker(aliveEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if c.masterAnswers(ctx, node, c.masterKey(node)) {
				_ = c.run(node, "true", cmdOpts{ctx: ctx, stdout: io.Discard, stderr: io.Discard})
			}
		}
	}()
	return cancel
}

// connArgs: what nixlxc itself passes to ssh to reach a node. Other nodes
// are reached through the entry node's already open control master (ssh -W
// over it), not with -J: -J would log in to the entry node again, and with
// password logins that means typing its password once more for every node.
func (c *Cluster) connArgs(node, cp string) []string {
	if c.isEntry(node) {
		return c.dest("")
	}
	// ssh expands % tokens in ProxyCommand itself, so the %C in the control
	// path is doubled to reach the inner ssh intact.
	inner := append(baseSSHOpts(strings.ReplaceAll(cp, "%", "%%")),
		"-o", "ControlMaster=no", "-W", "%h:%p", "root@"+c.cfg.PVEHost)
	return []string{"-o", "ProxyCommand=ssh " + shjoin(inner...), "root@" + node}
}

// sshHint: the command a user would type to reach that node.
func (c *Cluster) sshHint(node string, tty bool) string {
	t := ""
	if tty {
		t = "-t "
	}
	return "ssh " + t + strings.Join(c.dest(node), " ")
}

func (c *Cluster) controlPath() (string, error) {
	d, err := privateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "cm-%C"), nil
}

// baseSSHOpts: options for every ssh that rides on a control master. They
// never prompt (BatchMode): all logging in happens in ensureMaster.
func baseSSHOpts(cp string) []string {
	return append([]string{"-o", "BatchMode=yes"}, commonSSHOpts(cp)...)
}

func commonSSHOpts(cp string) []string {
	return []string{
		"-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=30",
		"-o", "ControlPath=" + cp,
	}
}

// masterArgs: the ssh arguments that start a control master for the node.
// batch: it may not ask anything.
func (c *Cluster) masterArgs(node, cp string, batch bool) []string {
	opts := commonSSHOpts(cp)
	if batch {
		opts = baseSSHOpts(cp)
	}
	args := append(opts, "-o", "ControlMaster=yes", "-o", "ControlPersist="+persistFor, "-f", "-N")
	return append(args, c.connArgs(node, cp)...)
}

// ensureMaster starts a control master for the node (once). This is the only
// place a login happens. In line mode on a terminal, ssh may ask for the root
// password (and about an unknown host key) itself, straight on the terminal,
// so nixlxc never sees the password. Otherwise nothing may be asked: a key
// login works, anything else is a *state.LoginNeeded (see Connect). Every
// later command reuses the connection.
func (c *Cluster) ensureMaster(node string) error { return c.ensureMasterCtx(nil, node) }

func (c *Cluster) ensureMasterCtx(ctx context.Context, node string) error {
	if !c.isEntry(node) {
		if err := c.openMaster(ctx, "", nil); err != nil {
			return err
		}
	}
	return c.openMaster(ctx, node, nil)
}

// openMaster opens the node's master. fe nil: as the Cluster's mode says
// (terminal prompts in line mode, BatchMode otherwise). fe set: through
// fe.RunInTerminal, where ssh asks on the real terminal.
func (c *Cluster) openMaster(ctx context.Context, node string, fe state.Frontend) error {
	key := c.masterKey(node)
	c.masterMu.Lock()
	defer c.masterMu.Unlock()
	if c.masterAnswers(ctx, node, key) {
		return nil
	}
	asks := fe != nil || c.interactive
	if !asks {
		c.mu.Lock()
		r := c.refused[key]
		c.mu.Unlock()
		if r.err != nil && time.Since(r.at) < refusedFor {
			return r.err
		}
	}
	cp, err := c.controlPath()
	if err != nil {
		return err
	}
	d, _ := privateDir()
	errf, err := os.CreateTemp(d, "ssh-err.")
	if err != nil {
		return err
	}
	defer os.Remove(errf.Name())
	defer errf.Close()

	var runErr error
	switch {
	case fe != nil:
		cmd := exec.Command("ssh", c.masterArgs(node, cp, false)...)
		cmd.Env = scrubbedEnv()
		// ssh asks for passwords and about host keys on /dev/tty, so its
		// prompts reach the terminal; its error messages land here.
		cmd.Stderr = errf
		runErr = fe.RunInTerminal(cmd, c.loginWhy(node))
		if ctx != nil && ctx.Err() != nil {
			return state.ErrCancelled
		}
	case c.interactive:
		logf("connecting to %s (if ssh asks for a password, it's root's password on that node)", c.who(node))
		runErr = runCmd("ssh", c.masterArgs(node, cp, false), cmdOpts{ctx: ctx, stderr: errf})
	default:
		runErr = runCmd("ssh", c.masterArgs(node, cp, true), cmdOpts{ctx: ctx, stderr: errf})
	}
	if errors.Is(runErr, state.ErrCancelled) {
		return runErr
	}
	if runErr != nil {
		msg, _ := os.ReadFile(errf.Name())
		if fe == nil && !c.interactive {
			if ln := c.loginNeeded(node, string(msg)); ln != nil {
				c.mu.Lock()
				c.refused[key] = refusal{time.Now(), ln}
				c.mu.Unlock()
				return ln
			}
		}
		return c.sshError(node, string(msg))
	}
	c.mu.Lock()
	c.masters[key] = time.Now()
	delete(c.refused, key)
	c.mu.Unlock()
	destCopy := c.connArgs(node, cp)
	addCleanup(func() {
		a := append(baseSSHOpts(cp), "-O", "exit")
		a = append(a, destCopy...)
		_ = runCmd("ssh", a, cmdOpts{stderr: io.Discard, atExit: true})
	})
	return nil
}

// Connect logs in to a node through fe's terminal ("" is the entry node).
// A key that works is used silently; otherwise ssh asks on the terminal.
func (c *Cluster) Connect(ctx context.Context, fe state.Frontend, node string) error {
	open := func(n string) error {
		err := c.openMaster(ctx, n, nil)
		var ln *state.LoginNeeded
		if errors.As(err, &ln) {
			return c.openMaster(ctx, n, fe)
		}
		return err
	}
	if err := open(""); err != nil {
		return err
	}
	if err := c.connect(ctx); err != nil {
		return err
	}
	if c.isEntry(node) {
		return nil
	}
	return open(node)
}

// who: the login a node is reached as, for messages.
func (c *Cluster) who(node string) string {
	if !c.isEntry(node) {
		return "root@" + node
	}
	return "root@" + c.cfg.PVEHost
}

// loginWhy: the sentence shown before ssh takes the terminal.
func (c *Cluster) loginWhy(node string) string {
	return fmt.Sprintf("ssh will now log in to %s as %s. If it asks for a password, that is root's on %s; nixlxc never sees it. "+
		"If it asks about the host key, compare the fingerprint with the node's own (Proxmox web UI, the node, Shell: ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub) before you answer yes. "+
		"To stop being asked, add your SSH public key to /root/.ssh/authorized_keys on one node.",
		c.nodeLabel(node), c.who(node), c.nodeLabel(node))
}

// loginNeeded: when a BatchMode login failed only because ssh would have had
// to ask something. A changed host key is never one of those.
func (c *Cluster) loginNeeded(node, stderr string) *state.LoginNeeded {
	label := c.nodeLabel(node)
	switch {
	case strings.Contains(stderr, "REMOTE HOST IDENTIFICATION HAS CHANGED"):
		return nil
	case strings.Contains(stderr, "Host key verification failed"), strings.Contains(stderr, "host key is known"),
		strings.Contains(stderr, "authenticity of host"):
		return &state.LoginNeeded{Node: label, Reason: fmt.Sprintf("This machine doesn't know %s's SSH host key yet. Connect once to compare its fingerprint and accept it.", label)}
	case strings.Contains(stderr, "Permission denied"):
		return &state.LoginNeeded{Node: label, Reason: fmt.Sprintf("%s needs a login: no SSH key was accepted, so ssh asks for root's password.", label)}
	}
	return nil
}

func (c *Cluster) sshError(node, stderr string) error {
	who := "root@" + c.cfg.PVEHost
	if !c.isEntry(node) {
		who = "root@" + node + " (through root@" + c.cfg.PVEHost + ")"
	}
	hint := c.sshHint(node, false)
	switch {
	case strings.Contains(stderr, "REMOTE HOST IDENTIFICATION HAS CHANGED"):
		return fmt.Errorf("the SSH host key of %s has CHANGED. Find out why before going on (reinstalled node, or something in between?). Only after checking, remove the old key with ssh-keygen -R and run: %s", who, hint)
	case strings.Contains(stderr, "Host key verification failed"), strings.Contains(stderr, "host key is known"):
		return fmt.Errorf("the SSH host key of %s was not accepted, so nothing was sent to it. Run this once, compare the fingerprint with the node's (Proxmox UI > node > Shell: ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub) and answer yes:\n    %s", who, hint)
	case strings.Contains(stderr, "Permission denied"):
		if !c.interactive && !uiOwnsTerminal() {
			return fmt.Errorf("the root SSH login to %s was refused. Without a terminal ssh can't ask for a password, so this needs an SSH key in /root/.ssh/authorized_keys on the node. Try: %s", who, hint)
		}
		return fmt.Errorf("the root SSH login to %s was refused. Check the password, and that the node allows root to log in with one (PermitRootLogin yes in /etc/ssh/sshd_config, which is Proxmox's default). To see ssh's own messages, try: %s", who, hint)
	}
	if strings.Contains(stderr, "Connection closed by") || strings.Contains(stderr, "Connection reset by") || strings.Contains(stderr, "Not allowed at this time") {
		return fmt.Errorf("%s closed the connection before a login. After several refused logins an SSH server blocks the address they came from for a while: wait two minutes without trying, then log in with: %s", who, hint)
	}
	last := strings.TrimSpace(stderr)
	if i := strings.LastIndex(last, "\n"); i >= 0 {
		last = last[i+1:]
	}
	return fmt.Errorf("can't SSH to %s: %s (try: %s)", who, printable(last), hint)
}

// run executes a shell command line on a node as root. cmd must be built
// with shq/shjoin. Secrets go in o.stdin, never in cmd.
func (c *Cluster) run(node, cmd string, o cmdOpts) error {
	if err := c.ensureMasterCtx(o.ctx, node); err != nil {
		return err
	}
	cp, _ := c.controlPath()
	args := append(baseSSHOpts(cp), "-o", "ControlMaster=auto", "-o", "ControlPersist=no")
	args = append(args, c.connArgs(node, cp)...)
	args = append(args, "--", cmd)
	return runCmd("ssh", args, o)
}

// output runs cmd on a node and returns its stdout. Its stderr is captured
// and the last line of it is part of the error: only for commands whose
// output is never secret.
func (c *Cluster) output(node, cmd string) ([]byte, error) { return c.outputCtx(nil, node, cmd) }

func (c *Cluster) outputCtx(ctx context.Context, node, cmd string) ([]byte, error) {
	if err := c.ensureMasterCtx(ctx, node); err != nil {
		return nil, err
	}
	var b, e bytes.Buffer
	err := c.run(node, cmd, cmdOpts{ctx: ctx, stdout: &b, stderr: &e})
	if errors.Is(err, state.ErrCancelled) {
		return nil, err
	}
	if err != nil {
		msg := lastLine(e.String())
		if msg != "" {
			msg = " (" + msg + ")"
		}
		return nil, fmt.Errorf("on %s: `%s` failed: %w%s", c.nodeLabel(node), printable(cmd), err, msg)
	}
	return b.Bytes(), nil
}

// lastLine: the last non-empty line of s, printable and at most 300 bytes.
func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "\n"); i >= 0 {
		s = s[i+1:]
	}
	s = printable(s)
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

func (c *Cluster) nodeLabel(node string) string {
	if node == "" {
		if e := c.entry(); e != "" {
			return e
		}
		return c.cfg.PVEHost
	}
	return node
}

// --- cluster state ------------------------------------------------------------
// The raw cluster reads (resourcesJSON, nodesJSON, ctConfigJSON) are kept
// apart from parsing, so another transport can supply the same JSON.

// resourcesJSON: GET /cluster/resources?type=vm, as JSON.
func (c *Cluster) resourcesJSON(ctx context.Context) ([]byte, error) {
	return c.outputCtx(ctx, "", "pvesh get /cluster/resources --type vm --output-format json")
}

// nodesJSON: GET /nodes, as JSON.
func (c *Cluster) nodesJSON(ctx context.Context) ([]byte, error) {
	return c.outputCtx(ctx, "", "pvesh get /nodes --output-format json")
}

// ctConfigJSON: GET /nodes/<node>/lxc/<vmid>/config, as JSON.
func (c *Cluster) ctConfigJSON(ctx context.Context, node, vmid string) ([]byte, error) {
	if !validNode(node) || !validVMID(vmid) {
		return nil, fmt.Errorf("invalid node %q or container %q", printable(node), printable(vmid))
	}
	return c.outputCtx(ctx, "", shjoin("pvesh", "get", "/nodes/"+node+"/lxc/"+vmid+"/config", "--output-format", "json"))
}

func (c *Cluster) refresh() error { return c.refreshCtx(nil) }

func (c *Cluster) refreshCtx(ctx context.Context) error {
	out, err := c.resourcesJSON(ctx)
	if err != nil {
		return err
	}
	ix, err := parseResources(out)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.idx = ix
	c.mu.Unlock()
	return nil
}

func (c *Cluster) index() *Index {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.idx
}

func (c *Cluster) find(name string) (CT, bool, error) {
	if c.index() == nil {
		if err := c.refresh(); err != nil {
			return CT{}, false, err
		}
	}
	return c.index().Find(name)
}

func (c *Cluster) nodeOf(vmid string) (string, error) {
	if ix := c.index(); ix == nil || ix.byID[vmid].Node == "" {
		if err := c.refresh(); err != nil {
			return "", err
		}
	}
	ct, ok := c.index().byID[vmid]
	if !ok {
		return "", fmt.Errorf("container %s not found in the cluster", vmid)
	}
	return ct.Node, nil
}

func (c *Cluster) nodes() ([]Node, error) { return c.nodesCtx(nil) }

func (c *Cluster) nodesCtx(ctx context.Context) ([]Node, error) {
	out, err := c.nodesJSON(ctx)
	if err != nil {
		return nil, err
	}
	return parseNodes(out)
}

// parseCTMounts: the bind-mount sources (mpN) of a container's config JSON.
func parseCTMounts(data []byte) ([]string, error) {
	mps, err := parseCTMountPoints(data)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, src := range mps {
		out = append(out, src)
	}
	sort.Strings(out)
	return out, nil
}

// parseCTMountPoints: mpN -> its source.
func parseCTMountPoints(data []byte) (map[string]string, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("unexpected container config from pvesh: %w", err)
	}
	out := map[string]string{}
	for k, v := range raw {
		if !reMPKey.MatchString(k) {
			continue
		}
		src, _, _ := strings.Cut(jsonString(v), ",")
		src = strings.TrimPrefix(src, "volume=")
		out[k] = printable(src)
	}
	return out, nil
}

var reMPKey = regexp.MustCompile(`^mp[0-9]{1,3}$`)

// --- containers -------------------------------------------------------------

// ctCommand: the node-side command that runs inner in a NixOS container.
// pct exec has no NixOS PATH, so a login shell by full path is used.
func ctCommand(vmid, inner string) string {
	return shjoin("pct", "exec", vmid, "--", nixosBin+"/bash", "-lc", inner)
}

func (c *Cluster) ctExec(vmid, inner string, o cmdOpts) error {
	node, err := c.nodeOf(vmid)
	if err != nil {
		return err
	}
	return c.run(node, ctCommand(vmid, inner), o)
}

// ctOutput runs inner in the container and returns its stdout. Errors never
// include the output (it may be a key).
func (c *Cluster) ctOutput(vmid, inner string) ([]byte, error) {
	var b bytes.Buffer
	err := c.ctExec(vmid, inner, cmdOpts{stdout: &b, stderr: io.Discard})
	return b.Bytes(), err
}

// pushScript: runs on the node. Content arrives on stdin into a private
// /dev/shm file, goes into the container as root 0600, and the temp file is
// removed on every exit (including a dropped connection).
const pushScript = `umask 077
f=$(mktemp -p /dev/shm nixlxc.XXXXXXXX) || exit 1
trap 'rm -f -- "$f"' EXIT
trap 'exit 129' HUP INT TERM PIPE
cat >"$f" && pct push "$1" "$f" "$2" --perms 600 --user 0 --group 0`

// ctPush copies content into the container at dst (root, 0600). The content
// only ever travels over SSH stdin.
func (c *Cluster) ctPush(vmid, dst string, content io.Reader) error {
	node, err := c.nodeOf(vmid)
	if err != nil {
		return err
	}
	return c.run(node, shjoin("bash", "-c", pushScript, "nixlxc-push", vmid, dst), cmdOpts{stdin: content})
}

func (c *Cluster) ctRunning(vmid string) (bool, error) {
	node, err := c.nodeOf(vmid)
	if err != nil {
		return false, err
	}
	out, err := c.output(node, shjoin("pct", "status", vmid))
	if err != nil {
		return false, err
	}
	return strings.Contains(string(out), "status: running"), nil
}
