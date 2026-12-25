package main

// Proxmox over root SSH from the dev box. One entry node is configured; the
// others are reached through it. Nothing is installed on Proxmox. Logging in
// is left to ssh: a key if one works, otherwise ssh asks for the root
// password on the terminal. Host keys are checked as usual: an unknown key is
// a question from ssh (or an error without a terminal), never silently
// accepted.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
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

type Cluster struct {
	cfg       *Config
	entryNode string
	masters   map[string]bool // destinations with a running control master
	idx       *Index
}

// connectCluster opens the control master to the entry node and learns its
// node name.
func connectCluster(cfg *Config) (*Cluster, error) {
	if err := requireCmds("ssh"); err != nil {
		return nil, err
	}
	if cfg.PVEHost == "" {
		return nil, errors.New("no Proxmox entry node configured (run nixlxc setup)")
	}
	c := &Cluster{cfg: cfg, masters: map[string]bool{}}
	out, err := c.output("", "hostname -s")
	if err != nil {
		return nil, err
	}
	n := strings.TrimSpace(string(out))
	if !validNode(n) {
		return nil, fmt.Errorf("root@%s reported an unexpected node name: %q", cfg.PVEHost, printable(n))
	}
	c.entryNode = n
	return c, nil
}

// dest: SSH options that pick the destination, as a user would type them.
// "" or the entry node's name means the entry node itself.
func (c *Cluster) dest(node string) []string {
	if node == "" || node == c.entryNode {
		return []string{"root@" + c.cfg.PVEHost}
	}
	return []string{"-J", "root@" + c.cfg.PVEHost, "root@" + node}
}

// connArgs: what nixlxc itself passes to ssh to reach a node. Other nodes
// are reached through the entry node's already open control master (ssh -W
// over it), not with -J: -J would log in to the entry node again, and with
// password logins that means typing its password once more for every node.
func (c *Cluster) connArgs(node, cp string) []string {
	if node == "" || node == c.entryNode {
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

// ensureMaster starts a control master for the node (once). This is the only
// place a login happens: on a terminal, ssh may ask for the root password
// (and about an unknown host key) itself, straight on the terminal, so
// nixlxc never sees the password. Every later command reuses the connection.
// Without a terminal nothing can be asked, so only key logins work.
func (c *Cluster) ensureMaster(node string) error {
	key := strings.Join(c.dest(node), " ")
	if c.masters[key] {
		return nil
	}
	if node != "" && node != c.entryNode {
		if err := c.ensureMaster(""); err != nil {
			return err
		}
	}
	cp, err := c.controlPath()
	if err != nil {
		return err
	}
	opts := baseSSHOpts(cp)
	if isTerminal() {
		opts = commonSSHOpts(cp)
		who := "root@" + c.cfg.PVEHost
		if node != "" && node != c.entryNode {
			who = "root@" + node
		}
		logf("connecting to %s (if ssh asks for a password, it's root's password on that node)", who)
	}
	d, _ := privateDir()
	errf, err := os.CreateTemp(d, "ssh-err.")
	if err != nil {
		return err
	}
	defer os.Remove(errf.Name())
	defer errf.Close()
	args := append(opts, "-o", "ControlMaster=yes", "-o", "ControlPersist=10m", "-f", "-N")
	args = append(args, c.connArgs(node, cp)...)
	runErr := runCmd("ssh", args, cmdOpts{stderr: errf})
	if runErr != nil {
		msg, _ := os.ReadFile(errf.Name())
		return c.sshError(node, string(msg))
	}
	c.masters[key] = true
	destCopy := c.connArgs(node, cp)
	addCleanup(func() {
		a := append(baseSSHOpts(cp), "-O", "exit")
		a = append(a, destCopy...)
		_ = runCmd("ssh", a, cmdOpts{stderr: io.Discard, atExit: true})
	})
	return nil
}

func (c *Cluster) sshError(node, stderr string) error {
	who := "root@" + c.cfg.PVEHost
	if node != "" && node != c.entryNode {
		who = "root@" + node + " (through root@" + c.cfg.PVEHost + ")"
	}
	hint := c.sshHint(node, false)
	switch {
	case strings.Contains(stderr, "REMOTE HOST IDENTIFICATION HAS CHANGED"):
		return fmt.Errorf("the SSH host key of %s has CHANGED. Find out why before going on (reinstalled node, or something in between?). Only after checking, remove the old key with ssh-keygen -R and run: %s", who, hint)
	case strings.Contains(stderr, "Host key verification failed"), strings.Contains(stderr, "host key is known"):
		return fmt.Errorf("the SSH host key of %s was not accepted, so nothing was sent to it. Run this once, compare the fingerprint with the node's (Proxmox UI > node > Shell: ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub) and answer yes:\n    %s", who, hint)
	case strings.Contains(stderr, "Permission denied"):
		if !isTerminal() {
			return fmt.Errorf("the root SSH login to %s was refused. Without a terminal ssh can't ask for a password, so this needs an SSH key in /root/.ssh/authorized_keys on the node. Try: %s", who, hint)
		}
		return fmt.Errorf("the root SSH login to %s was refused. Check the password, and that the node allows root to log in with one (PermitRootLogin yes in /etc/ssh/sshd_config, which is Proxmox's default). To see ssh's own messages, try: %s", who, hint)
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
	if err := c.ensureMaster(node); err != nil {
		return err
	}
	cp, _ := c.controlPath()
	args := append(baseSSHOpts(cp), "-o", "ControlMaster=auto", "-o", "ControlPersist=no")
	args = append(args, c.connArgs(node, cp)...)
	args = append(args, "--", cmd)
	return runCmd("ssh", args, o)
}

// output runs cmd on a node and returns its stdout (stderr to the terminal).
func (c *Cluster) output(node, cmd string) ([]byte, error) {
	if err := c.ensureMaster(node); err != nil {
		return nil, err
	}
	var b bytes.Buffer
	err := c.run(node, cmd, cmdOpts{stdout: &b})
	if err != nil {
		return nil, fmt.Errorf("on %s: `%s` failed: %w", c.nodeLabel(node), printable(cmd), err)
	}
	return b.Bytes(), nil
}

func (c *Cluster) nodeLabel(node string) string {
	if node == "" {
		if c.entryNode != "" {
			return c.entryNode
		}
		return c.cfg.PVEHost
	}
	return node
}

// --- cluster state ------------------------------------------------------------

func (c *Cluster) refresh() error {
	out, err := c.output("", "pvesh get /cluster/resources --type vm --output-format json")
	if err != nil {
		return err
	}
	ix, err := parseResources(out)
	if err != nil {
		return err
	}
	c.idx = ix
	return nil
}

func (c *Cluster) find(name string) (CT, bool, error) {
	if c.idx == nil {
		if err := c.refresh(); err != nil {
			return CT{}, false, err
		}
	}
	return c.idx.Find(name)
}

func (c *Cluster) nodeOf(vmid string) (string, error) {
	if c.idx == nil || c.idx.byID[vmid].Node == "" {
		if err := c.refresh(); err != nil {
			return "", err
		}
	}
	ct, ok := c.idx.byID[vmid]
	if !ok {
		return "", fmt.Errorf("container %s not found in the cluster", vmid)
	}
	return ct.Node, nil
}

func (c *Cluster) nodes() ([]Node, error) {
	out, err := c.output("", "pvesh get /nodes --output-format json")
	if err != nil {
		return nil, err
	}
	return parseNodes(out)
}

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

// findRunning: the host's container, which must exist and be running.
func (c *Cluster) findRunning(host string) (CT, error) {
	ct, ok, err := c.find(host)
	if err != nil {
		return CT{}, err
	}
	if !ok {
		return CT{}, fmt.Errorf("no container named '%s' in the cluster", host)
	}
	running, err := c.ctRunning(ct.VMID)
	if err != nil {
		return CT{}, err
	}
	if !running {
		return CT{}, fmt.Errorf("container %s (%s) is not running", ct.VMID, host)
	}
	return ct, nil
}

func sleep(d time.Duration) { time.Sleep(d) }
