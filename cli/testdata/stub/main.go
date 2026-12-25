// Command stub emulates the external programs nixlxc drives, for the e2e
// test: ssh, pct, pvesh, pvesm, pass-cli, hostname, mountpoint,
// systemd-escape, systemctl, mount.nfs, and a git wrapper. It is installed
// under each of those names (symlinks) and dispatches on argv[0].
//
// A small two-node cluster (pve1, pve2; pve3 offline) lives in $STUB_DIR.
// Fake ssh runs the remote command locally with bash, as if on the node,
// with node paths (/dev/shm, /tmp, /mnt/nas, ...) mapped into $STUB_DIR.
// Every invocation logs its argv and environment so the test can check
// that no secret ever appeared in either (except the token in the env of
// `pass-cli login`).
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

var dir = os.Getenv("STUB_DIR")

func main() {
	prog := filepath.Base(os.Args[0])
	args := os.Args[1:]
	logInvocation(prog, args)
	var code int
	switch prog {
	case "ssh":
		code = ssh(args)
	case "pct":
		code = pct(args)
	case "pvesh":
		code = pvesh(args)
	case "pvesm":
		code = pvesm(args)
	case "pass-cli":
		code = pass(args)
	case "hostname":
		fmt.Println(os.Getenv("STUB_NODE"))
	case "mountpoint":
		if len(args) == 2 && args[0] == "-q" {
			if _, err := os.Stat(filepath.Join(args[1], ".mounted")); err == nil {
				return
			}
			code = 1
		} else {
			code = 2
		}
	case "systemd-escape":
		p := args[len(args)-1]
		fmt.Println(strings.ReplaceAll(strings.Trim(p, "/"), "/", "-") + ".mount")
	case "systemctl", "mount.nfs":
	case "git":
		code = git(args)
	default:
		fmt.Fprintf(os.Stderr, "stub: unknown program %s\n", prog)
		code = 127
	}
	os.Exit(code)
}

// stubCfg: fake secrets the stubs compare against, from a file (not the
// environment, which is checked for leaks).
func stubCfg(key string) string {
	var m map[string]string
	if readJSON(filepath.Join(dir, "stubcfg.json"), &m) != nil || m[key] == "" {
		panic("stubcfg.json missing " + key)
	}
	return m[key]
}

func die(format string, a ...any) int {
	fmt.Fprintf(os.Stderr, "stub: "+format+"\n", a...)
	return 99
}

func appendLine(name string, v any) {
	b, _ := json.Marshal(v)
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		panic(err)
	}
	f.Write(append(b, '\n'))
	f.Close()
}

func logInvocation(prog string, args []string) {
	appendLine("argv.log", map[string]any{"prog": prog, "node": os.Getenv("STUB_NODE"), "argv": args})
	appendLine("env.log", map[string]any{"prog": prog, "argv": args, "env": os.Environ()})
}

func readJSON(p string, v any) error {
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func writeJSON(p string, v any) {
	os.MkdirAll(filepath.Dir(p), 0o700)
	b, _ := json.Marshal(v)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		panic(err)
	}
}

// --- ssh --------------------------------------------------------------------

// reProxy: other nodes are reached through the entry node's control master
// (never prompting, %C escaped for ProxyCommand's own token expansion).
var reProxy = regexp.MustCompile(`^ssh -o BatchMode=yes .*-o ControlPath=\S+/cm-%%C -o ControlMaster=no -W %h:%p (root@\S+)$`)

func ssh(args []string) int {
	var opts []string
	jump, dest, ctl := "", "", ""
	master := false
	i := 0
loop:
	for i < len(args) {
		a := args[i]
		switch {
		case a == "-o" && i+1 < len(args):
			opts = append(opts, args[i+1])
			i += 2
		case a == "-J" && i+1 < len(args):
			jump = args[i+1]
			i += 2
		case a == "-O" && i+1 < len(args):
			ctl = args[i+1]
			i += 2
		case a == "-f":
			master = true
			i++
		case a == "-N" || a == "-t" || a == "-T":
			i++
		case strings.HasPrefix(a, "-"):
			return die("ssh: unexpected option %s", a)
		default:
			dest = a
			i++
			break loop
		}
	}
	rest := args[i:]
	if len(rest) > 0 && rest[0] == "--" {
		rest = rest[1:]
	}
	joined := strings.Join(opts, "\n")
	// Only the control master may prompt (for a password or a host key);
	// everything that rides on it must not.
	batch := false
	for _, o := range opts {
		batch = batch || o == "BatchMode=yes"
	}
	if !master && !batch {
		return die("ssh without BatchMode=yes")
	}
	if master && batch {
		return die("control master with BatchMode=yes on a terminal: it could not ask for a password")
	}
	for _, o := range opts {
		if p, ok := strings.CutPrefix(o, "ProxyCommand="); ok {
			m := reProxy.FindStringSubmatch(p)
			if m == nil {
				return die("unexpected ProxyCommand: %s", p)
			}
			jump = m[1]
		}
	}
	if strings.Contains(strings.ToLower(joined), "stricthostkeychecking=no") || strings.Contains(joined, "UserKnownHostsFile=/dev/null") {
		return die("ssh with host key checking disabled")
	}
	cp := ""
	for _, o := range opts {
		if strings.HasPrefix(o, "ControlPath=") {
			cp = strings.TrimPrefix(o, "ControlPath=")
		}
	}
	if cp == "" {
		return die("ssh without ControlPath")
	}
	if st, err := os.Stat(filepath.Dir(cp)); err != nil || st.Mode().Perm() != 0o700 {
		return die("ControlPath dir is not a private 0700 dir")
	}
	if !strings.HasPrefix(dest, "root@") {
		return die("ssh destination must be root@: %s", dest)
	}
	host := strings.TrimPrefix(dest, "root@")
	entry := os.Getenv("STUB_ENTRY_ALIAS")
	node := ""
	if jump != "" {
		if jump != "root@"+entry {
			return die("unexpected jump host %s", jump)
		}
		node = host
	} else {
		if host != entry {
			return die("unexpected destination %s", dest)
		}
		node = os.Getenv("STUB_ENTRY_NODE")
	}
	if node != "pve1" && node != "pve2" {
		fmt.Fprintf(os.Stderr, "ssh: connect to host %s port 22: No route to host\n", node)
		return 255
	}
	if os.Getenv("STUB_UNKNOWN_HOSTKEY") == node {
		fmt.Fprintf(os.Stderr, "No ED25519 host key is known for %s and you have requested strict checking.\nHost key verification failed.\n", host)
		return 255
	}
	mfile := filepath.Join(dir, "masters", node)
	if ctl == "exit" {
		os.Remove(mfile)
		return 0
	}
	if master {
		os.MkdirAll(filepath.Dir(mfile), 0o700)
		os.WriteFile(mfile, []byte(cp), 0o600)
		return 0
	}
	if len(rest) == 0 {
		return die("ssh without a command")
	}
	cmd := strings.Join(rest, " ")
	nd := filepath.Join(dir, "nodes", node)
	for _, p := range []string{"shm", "tmp", "tun", "nas", "systemd"} {
		os.MkdirAll(filepath.Join(nd, p), 0o700)
	}
	r := strings.NewReplacer(
		"/dev/net/tun", filepath.Join(nd, "tun", "tun"),
		"/dev/shm", filepath.Join(nd, "shm"),
		"/tmp", filepath.Join(nd, "tmp"),
		"/mnt/nas", filepath.Join(nd, "nas"),
		"/etc/systemd/system", filepath.Join(nd, "systemd"),
	)
	c := exec.Command("bash", "-c", r.Replace(cmd))
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	if cmd == "bash -s" { // a script on stdin: map its paths too
		b, _ := io.ReadAll(os.Stdin)
		c.Stdin = strings.NewReader(r.Replace(string(b)))
	}
	c.Env = append(os.Environ(), "STUB_NODE="+node)
	if err := c.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		}
		return die("ssh: %v", err)
	}
	return 0
}

// --- cluster state ------------------------------------------------------------

type ct struct {
	VMID   int    `json:"vmid"`
	Name   string `json:"name"`
	Node   string `json:"node"`
	Status string `json:"status"`
}

func loadCTs() []ct {
	files, _ := filepath.Glob(filepath.Join(dir, "cts", "*.json"))
	var out []ct
	for _, f := range files {
		var c ct
		if readJSON(f, &c) == nil {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].VMID < out[j].VMID })
	return out
}

func ctPath(id string) string  { return filepath.Join(dir, "cts", id+".json") }
func ctfs(id, p string) string { return filepath.Join(dir, "ctfs", id, p) }

func loadCT(id string) (ct, bool) {
	var c ct
	return c, readJSON(ctPath(id), &c) == nil
}

func pvesh(args []string) int {
	switch strings.Join(args, " ") {
	case "get /cluster/resources --type vm --output-format json":
		res := []map[string]any{{"type": "qemu", "vmid": 900, "name": "music", "node": "pve2", "status": "running", "id": "qemu/900"}}
		for _, c := range loadCTs() {
			res = append(res, map[string]any{"type": "lxc", "vmid": c.VMID, "name": c.Name, "node": c.Node, "status": c.Status, "id": fmt.Sprintf("lxc/%d", c.VMID)})
		}
		b, _ := json.Marshal(res)
		fmt.Println(string(b))
	case "get /cluster/nextid":
		n := 100
		for _, c := range loadCTs() {
			if c.VMID >= n {
				n = c.VMID + 1
			}
		}
		fmt.Println(n)
	case "get /nodes --output-format json":
		fmt.Println(`[{"node":"pve2","status":"online"},{"node":"pve1","status":"online"},{"node":"pve3","status":"offline"}]`)
	default:
		return die("pvesh: unexpected %v", args)
	}
	return 0
}

func pvesm(args []string) int {
	if len(args) == 2 && args[0] == "path" && args[1] == "local:vztmpl/nixos-lxc-template.tar.xz" {
		fmt.Println("/var/lib/vz/template/cache/nixos-lxc-template.tar.xz")
		return 0
	}
	fmt.Fprintf(os.Stderr, "pvesm: no such volume\n")
	return 2
}

func pct(args []string) int {
	node := os.Getenv("STUB_NODE")
	if node == "" {
		return die("pct run outside a node")
	}
	if len(args) < 2 {
		return die("pct: %v", args)
	}
	id := args[1]
	if args[0] == "create" {
		if _, ok := loadCT(id); ok {
			return die("pct create: %s exists", id)
		}
		name := ""
		for i, a := range args {
			if a == "--hostname" {
				name = args[i+1]
			}
		}
		n, _ := strconv.Atoi(id)
		writeJSON(ctPath(id), ct{n, name, node, "stopped"})
		// Undo fake ssh's node path mapping so the record shows the real args.
		nd := filepath.Join(dir, "nodes", node)
		unmap := strings.NewReplacer(filepath.Join(nd, "tun", "tun"), "/dev/net/tun", filepath.Join(nd, "nas"), "/mnt/nas")
		for i := range args {
			args[i] = unmap.Replace(args[i])
		}
		writeJSON(filepath.Join(dir, "created", id+".json"), args)
		return 0
	}
	c, ok := loadCT(id)
	if !ok {
		return die("pct: no container %s", id)
	}
	if c.Node != node {
		fmt.Fprintf(os.Stderr, "Configuration file 'nodes/%s/lxc/%s.conf' does not exist\n", node, id)
		return 2
	}
	switch args[0] {
	case "start":
		c.Status = "running"
		writeJSON(ctPath(id), c)
	case "status":
		fmt.Printf("status: %s\n", c.Status)
	case "push":
		if len(args) < 4 || !strings.Contains(strings.Join(args[4:], " "), "--perms 600") {
			return die("pct push without --perms 600: %v", args)
		}
		data, err := os.ReadFile(args[2])
		if err != nil {
			return die("pct push: %v", err)
		}
		dst := ctfs(id, args[3])
		os.MkdirAll(filepath.Dir(dst), 0o700)
		if err := os.WriteFile(dst, data, 0o600); err != nil {
			return die("pct push: %v", err)
		}
	case "exec":
		if len(args) != 6 || args[2] != "--" || args[3] != "/run/current-system/sw/bin/bash" || args[4] != "-lc" {
			return die("pct exec: unexpected form %v", args)
		}
		if c.Status != "running" {
			return die("container %s not running", id)
		}
		return inContainer(c, id, args[5])
	default:
		return die("pct: unexpected %v", args)
	}
	return 0
}

func tsState(id string) string {
	b, err := os.ReadFile(filepath.Join(dir, "ts", id))
	if err != nil {
		return "NeedsLogin"
	}
	return string(b)
}

func setTS(id, s string) {
	os.MkdirAll(filepath.Join(dir, "ts"), 0o700)
	os.WriteFile(filepath.Join(dir, "ts", id), []byte(s), 0o600)
}

var reAuthKey = regexp.MustCompile(`--auth-key=file:(\S+)`)

func inContainer(c ct, id, inner string) int {
	appendLine("ctexec.log", map[string]any{"vmid": id, "name": c.Name, "cmd": inner})
	switch {
	case inner == "getent hosts github.com && getent hosts cache.nixos.org":
	case inner == "install -d -m 0700 -o root -g root /var/lib/secrets":
		os.MkdirAll(ctfs(id, "/var/lib/secrets"), 0o700)
	case strings.HasPrefix(inner, "nixos-rebuild switch --flake "):
		ref := strings.Trim(strings.TrimPrefix(inner, "nixos-rebuild switch --flake "), "'")
		os.WriteFile(ctfs(id, "/rebuilt-from"), []byte(ref), 0o600)
		fmt.Printf("stub: building the system configuration %s...\n", ref)
		if strings.HasPrefix(ref, "path:") {
			if _, err := os.Stat(ctfs(id, "/root/nixos-configs/extracted")); err != nil {
				return die("rebuild from path: but no checkout was extracted")
			}
		}
	case inner == "systemctl restart admin-ssh.service":
	case strings.HasPrefix(inner, "systemctl is-active --quiet admin-ssh.service && find /var/lib/ssh-authorized-keys"):
		b, _ := os.ReadFile(ctfs(id, "/var/lib/secrets/admin-ssh.env"))
		if os.Getenv("STUB_ADMIN_FAIL") == "1" || !strings.HasPrefix(string(b), "ADMIN_SSH_KEY=ssh-") {
			return 1
		}
	case strings.HasPrefix(inner, "systemctl restart "):
	case inner == "tailscale status --json --peers=false":
		fmt.Printf(`{"BackendState":%q,"Self":{"DNSName":"%s.tailnet.invalid."}}`+"\n", tsState(id), c.Name)
	case inner == "headscale preauthkeys create --tags tag:services --expiration 10m -o json":
		if c.Name != "headscale" {
			return die("minting outside the headscale container")
		}
		appendLine("mints.log", id)
		fmt.Printf(`{"id":"7","key":%q,"reusable":false,"ephemeral":false}`+"\n", stubCfg("preauth"))
	case strings.HasPrefix(inner, "sed -n ") && strings.HasSuffix(inner, " /var/lib/secrets/headscale.env"):
		b, err := os.ReadFile(ctfs(id, "/var/lib/secrets/headscale.env"))
		if err != nil {
			return 2
		}
		for _, l := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(l, "HEADSCALE_SERVER_URL="); ok {
				fmt.Println(v)
			}
		}
	case strings.HasPrefix(inner, "tailscale up --reset --login-server="):
		m := reAuthKey.FindStringSubmatch(inner)
		if m == nil {
			return die("tailscale up without --auth-key=file:")
		}
		k, err := os.ReadFile(ctfs(id, m[1]))
		if err != nil || string(k) != stubCfg("preauth") {
			return die("auth key file missing or wrong")
		}
		if !strings.Contains(inner, " --ssh --timeout=90s") {
			return die("tailscale up flags")
		}
		setTS(id, "Running")
		fmt.Println("Success.")
	case inner == "rm -f /var/lib/secrets/tailscale-authkey":
		os.Remove(ctfs(id, "/var/lib/secrets/tailscale-authkey"))
	case inner == "tailscale logout":
		setTS(id, "NeedsLogin")
	case strings.HasPrefix(inner, "rm -rf /root/nixos-configs && mkdir -p /root/nixos-configs && tar -xf /root/nixos-configs.tar"):
		tarball := ctfs(id, "/root/nixos-configs.tar")
		out, err := exec.Command("tar", "-tf", tarball).Output()
		if err != nil || !strings.Contains(string(out), "flake.nix") {
			return die("checkout tarball missing or not a tar of the repo")
		}
		os.Remove(tarball)
		os.MkdirAll(ctfs(id, "/root/nixos-configs"), 0o700)
		os.WriteFile(ctfs(id, "/root/nixos-configs/extracted"), out, 0o600)
	default:
		return die("unknown container command: %s", inner)
	}
	return 0
}

// --- pass-cli -------------------------------------------------------------------

type vfield struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Value string `json:"value"`
}

type vitem struct {
	ID      string   `json:"id"`
	Title   string   `json:"title"`
	Vault   string   `json:"vault"`
	ShareID string   `json:"share_id"`
	Fields  []vfield `json:"fields"`
}

func loadItems() []vitem {
	files, _ := filepath.Glob(filepath.Join(dir, "vault", "*.json"))
	var out []vitem
	for _, f := range files {
		var it vitem
		if readJSON(f, &it) == nil {
			out = append(out, it)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

var reRef = regexp.MustCompile(`\{\{ pass://([^/]+)/([^/]+)/([^/ ]+) \}\}`)

func pass(args []string) int {
	sd := os.Getenv("PROTON_PASS_SESSION_DIR")
	if sd == "" || os.Getenv("PROTON_PASS_KEY_PROVIDER") != "fs" {
		return die("pass-cli without PROTON_PASS_SESSION_DIR / KEY_PROVIDER=fs")
	}
	sess := filepath.Join(sd, "session")
	if len(args) == 0 {
		return die("pass-cli: no command")
	}
	if args[0] == "login" {
		role := ""
		switch os.Getenv("PROTON_PASS_PERSONAL_ACCESS_TOKEN") {
		case stubCfg("viewer"):
			role = "viewer"
		case stubCfg("editor"):
			role = "editor"
		default:
			fmt.Fprintln(os.Stderr, "Error: invalid token")
			return 1
		}
		os.WriteFile(sess, []byte(role), 0o600)
		return 0
	}
	if os.Getenv("PROTON_PASS_PERSONAL_ACCESS_TOKEN") != "" {
		return die("token present in the environment of pass-cli %s", args[0])
	}
	if args[0] == "logout" {
		os.Remove(sess)
		return 0
	}
	roleB, err := os.ReadFile(sess)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error: not logged in")
		return 1
	}
	role := string(roleB)
	items := loadItems()
	find := func(vault, title string) *vitem {
		for i := range items {
			if items[i].Vault == vault && items[i].Title == title {
				return &items[i]
			}
		}
		return nil
	}
	flag := func(name string) string {
		for i, a := range args {
			if a == name && i+1 < len(args) {
				return args[i+1]
			}
		}
		return ""
	}
	switch {
	case args[0] == "info":
	case args[0] == "inject":
		in, err := os.ReadFile(flag("--in-file"))
		if err != nil {
			return die("inject: %v", err)
		}
		for _, l := range strings.Split(string(in), "\n") {
			if strings.HasPrefix(strings.TrimSpace(l), "#") {
				return die("inject: a comment line reached pass-cli (templates must be stripped)")
			}
		}
		var missing bool
		out := reRef.ReplaceAllStringFunc(string(in), func(ref string) string {
			m := reRef.FindStringSubmatch(ref)
			if it := find(m[1], m[2]); it != nil {
				for _, f := range it.Fields {
					if f.Name == m[3] {
						return f.Value
					}
				}
			}
			missing = true
			return ref
		})
		if missing {
			fmt.Fprintln(os.Stderr, "Error: could not resolve a reference")
			return 1
		}
		if err := os.WriteFile(flag("--out-file"), []byte(out), 0o600); err != nil {
			return die("inject: %v", err)
		}
	case args[0] == "item" && len(args) > 1 && args[1] == "list":
		var res []map[string]string
		for _, it := range items {
			if it.Vault == flag("--vault-name") {
				res = append(res, map[string]string{"id": it.ID, "title": it.Title, "share_id": it.ShareID})
			}
		}
		b, _ := json.Marshal(map[string]any{"items": res})
		fmt.Println(string(b))
	case args[0] == "item" && len(args) > 1 && args[1] == "view":
		it := find(flag("--vault-name"), flag("--item-title"))
		if it == nil {
			return 1
		}
		var fs []map[string]string
		for _, f := range it.Fields {
			fs = append(fs, map[string]string{"name": f.Name, "type": f.Type})
		}
		b, _ := json.Marshal(map[string]any{"item": map[string]any{"id": it.ID, "title": it.Title, "content": map[string]any{"extra_fields": fs}}})
		fmt.Println(string(b))
	case args[0] == "item" && len(args) > 2 && args[1] == "create" && args[2] == "note":
		if role != "editor" {
			fmt.Fprintln(os.Stderr, "Error: permission denied")
			return 1
		}
		if flag("--from-template") != "-" {
			return die("item create not from stdin")
		}
		var tmpl struct {
			Title       string `json:"title"`
			Note        string `json:"note"`
			ExtraFields []struct {
				Kind, Title, Value string
			} `json:"extra_fields"`
		}
		b, _ := io.ReadAll(os.Stdin)
		if err := json.Unmarshal(b, &tmpl); err != nil {
			return die("item create: bad JSON")
		}
		it := vitem{ID: fmt.Sprintf("item-%d", len(items)+100), Title: tmpl.Title, Vault: flag("--vault-name"), ShareID: "share-1"}
		for _, f := range tmpl.ExtraFields {
			it.Fields = append(it.Fields, vfield{f.Title, f.Kind, f.Value})
		}
		writeJSON(filepath.Join(dir, "vault", it.ID+".json"), it)
	case args[0] == "item" && len(args) > 1 && args[1] == "delete":
		if role != "editor" {
			return 1
		}
		p := filepath.Join(dir, "vault", flag("--item-id")+".json")
		var it vitem
		if readJSON(p, &it) != nil || it.ShareID != flag("--share-id") {
			return 1
		}
		os.Remove(p)
	default:
		return die("pass-cli: unexpected %v", args)
	}
	return 0
}

// --- git ------------------------------------------------------------------------

func git(args []string) int {
	for _, a := range args {
		if a == "ls-remote" {
			if os.Getenv("STUB_PUBLIC") == "1" {
				return 0
			}
			return 2
		}
	}
	real := os.Getenv("STUB_REAL_GIT")
	if err := syscall.Exec(real, append([]string{"git"}, args...), os.Environ()); err != nil {
		return die("exec git: %v", err)
	}
	return 0
}
