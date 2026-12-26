// Command stub emulates the external programs nixlxc drives, for the e2e
// test: ssh, pct, pvesh, pvesm, pass-cli, hostname, mountpoint, findmnt,
// touch, showmount, systemd-escape, systemctl, mount.nfs, nix, nix-store, and
// a git wrapper.
// It is installed under each of those names (symlinks) and dispatches on
// argv[0].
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
	"time"

	"golang.org/x/term"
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
	case "vzdump":
		appendLine("vzdump.log", args)
		if os.Getenv("STUB_BACKUP_FAIL") == "1" {
			code = die("vzdump: no space left on device")
		}
	case "nix":
		code = nix(args)
	case "nix-store":
		code = nixStore(args)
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
	case "systemctl":
		code = systemctl(args)
	case "findmnt":
		code = findmnt(args)
	case "touch":
		code = touch(args)
	case "showmount":
		code = showmount(args)
	case "mount.nfs":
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
	if master && batch && os.Getenv("STUB_ALLOW_BATCH_MASTER") != "1" {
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
	// A node without a usable key: a BatchMode login is refused, a login
	// that may ask succeeds (as if the password was typed).
	if os.Getenv("STUB_NEEDS_PASSWORD") == node && master && batch {
		fmt.Fprintf(os.Stderr, "root@%s: Permission denied (publickey,password).\n", host)
		return 255
	}
	mfile := filepath.Join(dir, "masters", node)
	if ctl == "check" {
		if _, err := os.Stat(mfile); err != nil {
			return 255
		}
		return 0
	}
	if ctl == "exit" {
		os.Remove(mfile)
		return 0
	}
	// STUB_PASSWORD_PROMPT=1: a master that may ask does ask, on /dev/tty
	// as ssh does, and takes any answer.
	if master && !batch && os.Getenv("STUB_PASSWORD_PROMPT") == "1" {
		tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
		if err != nil {
			return die("ssh: no terminal to ask for the password on: %v", err)
		}
		fmt.Fprintf(tty, "root@%s's password: ", host)
		b := make([]byte, 256)
		n, _ := tty.Read(b)
		fmt.Fprint(tty, "\r\n")
		tty.Close()
		appendLine("passwords.log", map[string]any{"node": node, "typed": n > 1})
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
	for _, p := range []string{"shm", "tmp", "tun", "nas", "systemd", "net/vmbr0"} {
		os.MkdirAll(filepath.Join(nd, p), 0o700)
	}
	r := strings.NewReplacer(
		"/dev/net/tun", filepath.Join(nd, "tun", "tun"),
		"/dev/shm", filepath.Join(nd, "shm"),
		"/tmp", filepath.Join(nd, "tmp"),
		"/mnt/nas", filepath.Join(nd, "nas"),
		"/etc/systemd/system", filepath.Join(nd, "systemd"),
		"/sys/class/net", filepath.Join(nd, "net"),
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
	if code, ok := pveshSDN(args); ok {
		return code
	}
	switch strings.Join(args, " ") {
	case "get /cluster/resources --type vm --output-format json":
		res := []map[string]any{{"type": "qemu", "vmid": 900, "name": "music", "node": "pve2", "status": "running", "id": "qemu/900"}}
		for _, c := range loadCTs() {
			res = append(res, map[string]any{"type": "lxc", "vmid": c.VMID, "name": c.Name, "node": c.Node, "status": c.Status, "id": fmt.Sprintf("lxc/%d", c.VMID)})
		}
		b, _ := json.Marshal(res)
		fmt.Println(string(b))
	case "get /nodes/pve1/storage/local/content --content backup --vmid 101 --output-format json":
		fmt.Println(`[{"volid":"local:backup/1","ctime":1,"notes":"nixlxc: before an update"},{"volid":"local:backup/2","ctime":2,"notes":"nixlxc: before an update"},{"volid":"local:backup/3","ctime":3,"notes":"nixlxc: before an update"},{"volid":"local:backup/4","ctime":4,"notes":"nixlxc: before an update"},{"volid":"local:backup/own","ctime":0,"notes":"mine"}]`)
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
		if m := reCTConfig.FindStringSubmatch(strings.Join(args, " ")); m != nil {
			return ctConfig(m[1], m[2])
		}
		return die("pvesh: unexpected %v", args)
	}
	return 0
}

// templatePath: where the node keeps a template volume ("" for a storage it
// doesn't have).
func templatePath(volid string) string {
	name, ok := strings.CutPrefix(volid, "local:vztmpl/")
	if !ok {
		return ""
	}
	return filepath.Join(dir, "nodes", os.Getenv("STUB_NODE"), "vz", name)
}

// pvesm: like the real one, path answers for files that don't exist too.
func pvesm(args []string) int {
	switch {
	case len(args) == 2 && args[0] == "path" && templatePath(args[1]) != "":
		fmt.Println(templatePath(args[1]))
	case strings.Join(args, " ") == "status --content backup":
		if os.Getenv("STUB_NO_BACKUP") != "1" {
			fmt.Println("Name Type Status Total Used Available %\nlocal dir active 100000000 10000000 90000000 10.00%")
		}
	case args[0] == "free":
		appendLine("freed.log", args[1])
	case strings.Join(args, " ") == "status --content rootdir":
		store := os.Getenv("STUB_STORE")
		if store == "" {
			store = "local-lvm"
		}
		fmt.Printf("Name             Type     Status           Total            Used       Available        %%\n%-10s    lvmthin     active       100000000        10000000        90000000   10.00%%\nold-disk         dir   inactive               0               0               0    0.00%%\n", store)
	default:
		fmt.Fprintf(os.Stderr, "pvesm: storage does not exist\n")
		return 2
	}
	return 0
}

// nix: `nix build .#lxc-template` prints a directory with an image in it.
func nix(args []string) int {
	if args[len(args)-1] != ".#lxc-template" {
		return nixBuild(args)
	}
	out := filepath.Join(dir, "nixout")
	os.MkdirAll(filepath.Join(out, "tarball"), 0o700)
	os.WriteFile(filepath.Join(out, "tarball", "nixos-image-stub.tar.xz"), []byte(strings.Repeat("stub image ", 50000)), 0o600)
	fmt.Println(out)
	return 0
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
		if st, err := os.Stat(templatePath(args[2])); err != nil || st.Size() == 0 {
			fmt.Fprintf(os.Stderr, "unable to create CT %s - volume '%s' does not exist\n", id, args[2])
			return 255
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
	case "set":
		var cur []string
		readJSON(filepath.Join(dir, "created", id+".json"), &cur)
		unmap := strings.NewReplacer(filepath.Join(dir, "nodes", node, "nas"), "/mnt/nas")
		for _, a := range args[2:] {
			cur = append(cur, unmap.Replace(a))
		}
		writeJSON(filepath.Join(dir, "created", id+".json"), cur)
	case "reboot":
		appendLine("reboots.log", id)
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
	if code, ok := inContainerCerts(c, id, inner); ok {
		return code
	}
	if c.Name == "ca" && (strings.Contains(inner, "tailscale") || strings.Contains(inner, "getent") || strings.Contains(inner, "nixos-rebuild")) {
		return die("the CA has no tailnet, DNS or internet: %s", inner)
	}
	switch {
	case inner == "getent hosts github.com && getent hosts cache.nixos.org":
	case inner == "install -d -m 0700 -o root -g root /var/lib/secrets":
		os.MkdirAll(ctfs(id, "/var/lib/secrets"), 0o700)
	case strings.HasPrefix(inner, "nixos-rebuild switch --flake "):
		ref := strings.Trim(strings.TrimSuffix(strings.TrimPrefix(inner, "nixos-rebuild switch --flake "), " 2>&1"), "'")
		os.WriteFile(ctfs(id, "/rebuilt-from"), []byte(ref), 0o600)
		fmt.Printf("stub: building the system configuration %s...\n", ref)
		// STUB_REBUILD_LINES=n: a rebuild that prints n lines, one every
		// STUB_REBUILD_MS milliseconds (default 50), so a UI can be seen
		// streaming it and can cancel it part-way.
		if n, _ := strconv.Atoi(os.Getenv("STUB_REBUILD_LINES")); n > 0 {
			ms, _ := strconv.Atoi(os.Getenv("STUB_REBUILD_MS"))
			if ms <= 0 {
				ms = 50
			}
			for i := 1; i <= n; i++ {
				fmt.Printf("building '/nix/store/%032d-unit-%d.drv'...\n", i, i)
				time.Sleep(time.Duration(ms) * time.Millisecond)
			}
		}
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
	case inner == "systemctl restart headscale.service":
		if v := envValue(id, "headscale", "HEADSCALE_DNS_BASE_DOMAIN"); v == strings.ToLower(v) && v != "" {
			os.WriteFile(filepath.Join(dir, "tailnet-domain"), []byte(v), 0o600)
		}
	case strings.HasPrefix(inner, "systemctl restart "):
	case inner == "tailscale status --json --peers=false":
		fmt.Printf(`{"BackendState":%q,"Self":{"DNSName":"%s.%s."}}`+"\n", tsState(id), c.Name, tailnetDomain())
	case strings.HasPrefix(inner, "tr -d '\\n' </etc/nixlxc/host.json"):
		b, _ := os.ReadFile(ctfs(id, "/etc/nixlxc/host.json"))
		fmt.Printf("%s\ntcp LISTEN 0 128 0.0.0.0:22 0.0.0.0:* users:((\"sshd\",pid=3,fd=6))\ntcp LISTEN 0 128 *:4533 *:* users:((\"navidrome\",pid=4,fd=6))\n--units\n3\tsshd.service\tSSH Daemon\n4\tnavidrome.service\tNavidrome Media Server\n", b)
	case inner == "hostname -F /etc/hostname":
	case inner == "cat /etc/nixlxc/host.json", strings.HasPrefix(inner, "systemctl is-active --quiet gitea gitea-setup && cat "):
		// host.json, or Gitea's SSH host key: whatever the test put there.
		b, err := os.ReadFile(ctfs(id, inner[strings.LastIndex(inner, " ")+1:]))
		if err != nil {
			return 1
		}
		os.Stdout.Write(b)
	case inner == "nixlxc-fetch-repo --check":
		b, err := os.ReadFile(ctfs(id, "/reaches-gitea"))
		if err != nil {
			return die("nixlxc-fetch-repo: command not found")
		}
		os.Stdout.Write(b)
		if !strings.Contains(string(b), "yes") {
			return 1
		}
	case strings.HasPrefix(inner, "curl -fsS --max-time 15 "):
		key := "mkey:here"
		if !strings.Contains(inner, "http://127.0.0.1:8080/key?v=138") && os.Getenv("STUB_OTHER_HEADSCALE") == "1" {
			key = "mkey:elsewhere"
		}
		fmt.Printf(`{"publicKey":%q}`+"\n", key)
	case inner == "headscale preauthkeys create --tags tag:services --expiration 10m -o json",
		inner == "headscale preauthkeys create --tags tag:services --expiration 2h -o json":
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
		os.MkdirAll(ctfs(id, "/root/nixos-configs"), 0o700)
		if err := exec.Command("tar", "-xf", tarball, "-C", ctfs(id, "/root/nixos-configs")).Run(); err != nil {
			return die("unpacking the checkout: %v", err)
		}
		os.Remove(tarball)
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
	sess := filepath.Join(sd, "session.json")
	if len(args) == 0 {
		return die("pass-cli: no command")
	}
	if args[0] == os.Getenv("STUB_PASS_SLOW") {
		os.WriteFile(filepath.Join(dir, "slow"), nil, 0o600)
		time.Sleep(5 * time.Second)
	}
	if args[0] == "login" {
		role := ""
		if os.Getenv("PROTON_PASS_PERSONAL_ACCESS_TOKEN") == "" {
			return webLogin(sess)
		}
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
		if os.Getenv("STUB_LOGOUT_FAILS") == "1" {
			fmt.Fprintln(os.Stderr, "Error logging out")
			return 1
		}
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
	case args[0] == "vault" && len(args) > 1 && args[1] == "list":
		var names []string
		b, _ := os.ReadFile(filepath.Join(dir, "vaults"))
		var vs []map[string]string
		for _, n := range append(append(names, "PassCLI"), strings.Fields(string(b))...) {
			vs = append(vs, map[string]string{"name": n, "share_id": "share-1"})
		}
		out, _ := json.Marshal(map[string]any{"vaults": vs})
		fmt.Println(string(out))
	case args[0] == "vault" && len(args) == 4 && args[1] == "create" && args[2] == "--name" && role == "editor":
		f, _ := os.OpenFile(filepath.Join(dir, "vaults"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		fmt.Fprintln(f, args[3])
		f.Close()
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
		var fs []map[string]any
		for _, f := range it.Fields {
			kind := strings.ToUpper(f.Type[:1]) + f.Type[1:]
			fs = append(fs, map[string]any{"name": f.Name, "content": map[string]string{kind: f.Value}})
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
		it := vitem{ID: fmt.Sprintf("item-%d", time.Now().UnixNano()), Title: tmpl.Title, Vault: flag("--vault-name"), ShareID: "share-1"}
		for _, f := range tmpl.ExtraFields {
			it.Fields = append(it.Fields, vfield{f.Title, f.Kind, f.Value})
		}
		writeJSON(filepath.Join(dir, "vault", it.ID+".json"), it)
		fmt.Println(it.ID)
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

// webLogin: pass-cli's browser login. It prints the link, then asks for the
// extra password on the terminal; the stub's is 's "extra".
func webLogin(sess string) int {
	fmt.Printf("\nPlease open the following URL in your browser to complete authentication:\n\nhttps://account.example.invalid/desktop/login?x=1\n\nWaiting for authentication to complete...\n")
	fmt.Print("Enter Pass extra password: ")
	pw, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Println()
	if err != nil || string(pw) != stubCfg("extra") {
		fmt.Fprintln(os.Stderr, "Error: wrong extra password")
		return 1
	}
	os.WriteFile(sess, []byte("editor"), 0o600)
	return 0
}

// --- git ------------------------------------------------------------------------

func git(args []string) int {
	for _, a := range args {
		if a == "ls-remote" && strings.Contains(strings.Join(args, " "), "https://github.com/") {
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

// --- container config -----------------------------------------------------------

var reCTConfig = regexp.MustCompile(`^get /nodes/([a-z0-9-]+)/lxc/([0-9]+)/config --output-format json$`)

// ctConfig: the container's config, with the mpN entries, the second network card
// and the console mode it was created with or was given later.
func ctConfig(node, id string) int {
	c, ok := loadCT(id)
	if !ok || c.Node != node {
		fmt.Fprintf(os.Stderr, "Configuration file 'nodes/%s/lxc/%s.conf' does not exist\n", node, id)
		return 2
	}
	cfg := map[string]string{"hostname": c.Name, "ostype": "unmanaged"}
	var args []string
	readJSON(filepath.Join(dir, "created", id+".json"), &args)
	for i, a := range args {
		if (strings.HasPrefix(a, "--mp") || a == "--cmode") && i+1 < len(args) {
			cfg[strings.TrimPrefix(a, "--")] = args[i+1]
		}
		if a == "--net1" && i+1 < len(args) { // Proxmox adds these two itself
			cfg["net1"] = args[i+1] + ",hwaddr=BC:24:11:00:00:01,type=veth"
		}
	}
	b, _ := json.Marshal(cfg)
	fmt.Println(string(b))
	return 0
}

// --- NAS ------------------------------------------------------------------------
// The NAS is $STUB_DIR/nasfs/<export path>. An export that exists there can
// be mounted; mounting replaces the node's (empty) local folder with a
// symlink to it, so every node that mounts it sees the same files, as with
// NFS. <export>/.mounted holds "<source> <fstype>" for findmnt and marks the
// mount for mountpoint. STUB_NAS_RO=<export path> makes that export
// read-only; STUB_SHOWMOUNT_FAIL=1 makes showmount fail.

func nasDir(export string) string { return filepath.Join(dir, "nasfs", export) }

func unitField(unit, key string) string {
	b, _ := os.ReadFile(filepath.Join(dir, "nodes", os.Getenv("STUB_NODE"), "systemd", unit))
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, key+"="); ok {
			return v
		}
	}
	return ""
}

func systemctl(args []string) int {
	if len(args) == 0 {
		return die("systemctl without arguments")
	}
	switch args[0] {
	case "daemon-reload", "enable":
		return 0
	case "is-active":
		where := unitField(args[len(args)-1], "Where")
		if _, err := os.Stat(filepath.Join(where, ".mounted")); where != "" && err == nil {
			return 0
		}
		return 3
	case "start", "restart":
		unit := args[1]
		what, where := unitField(unit, "What"), unitField(unit, "Where")
		_, export, ok := strings.Cut(what, ":")
		if !ok || where == "" {
			return die("systemctl %s: unit %s not found or incomplete", args[0], unit)
		}
		src := nasDir(export)
		if st, err := os.Stat(src); err != nil || !st.IsDir() {
			fmt.Fprintf(os.Stderr, "mount.nfs: access denied by server while mounting %s\n", what)
			return 1
		}
		if fi, err := os.Lstat(where); err == nil {
			if fi.Mode()&os.ModeSymlink != 0 || fi.IsDir() {
				if err := os.Remove(where); err != nil {
					return die("systemctl %s: %v", args[0], err)
				}
			}
		}
		if err := os.Symlink(src, where); err != nil {
			return die("systemctl %s: %v", args[0], err)
		}
		os.WriteFile(filepath.Join(src, ".mounted"), []byte(what+" nfs4"), 0o644)
		return 0
	}
	return die("systemctl: unexpected %v", args)
}

func findmnt(args []string) int {
	col, mp, target := "", "", ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-n", "-r":
		case "-o":
			i++
			col = args[i]
		case "--mountpoint":
			i++
			mp = args[i]
		case "-T":
			i++
			target = args[i]
		default:
			return die("findmnt: unexpected %v", args)
		}
	}
	at := ""
	switch {
	case mp != "":
		if _, err := os.Stat(filepath.Join(mp, ".mounted")); err != nil {
			return 1
		}
		at = mp
	case target != "":
		p := target
		if p == "." {
			p = os.Getenv("PWD")
		}
		for d := p; ; d = filepath.Dir(d) {
			if _, err := os.Stat(filepath.Join(d, ".mounted")); err == nil {
				at = d
				break
			}
			if d == "/" || d == "." {
				break
			}
		}
	default:
		return die("findmnt without --mountpoint or -T")
	}
	t, src, fs := "/", "/dev/sda1", "ext4"
	if at != "" {
		b, _ := os.ReadFile(filepath.Join(at, ".mounted"))
		f := strings.Fields(string(b))
		if len(f) != 2 {
			return die("findmnt: bad .mounted in %s", at)
		}
		t, src, fs = at, f[0], f[1]
	}
	switch col {
	case "TARGET":
		fmt.Println(t)
	case "SOURCE":
		fmt.Println(src)
	case "FSTYPE":
		fmt.Println(fs)
	default:
		return die("findmnt: unexpected column %s", col)
	}
	return 0
}

func touch(args []string) int {
	for _, a := range args {
		if a == "--" {
			continue
		}
		p := a
		if !filepath.IsAbs(p) {
			p = filepath.Join(os.Getenv("PWD"), p)
		}
		if ro := os.Getenv("STUB_NAS_RO"); ro != "" {
			d, _ := filepath.EvalSymlinks(filepath.Dir(p))
			r, _ := filepath.EvalSymlinks(nasDir(ro))
			if d != "" && d == r {
				fmt.Fprintf(os.Stderr, "touch: cannot touch '%s': Read-only file system\n", a)
				return 1
			}
		}
		appendLine("touch.log", map[string]string{"node": os.Getenv("STUB_NODE"), "path": p})
		f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			fmt.Fprintf(os.Stderr, "touch: cannot touch '%s': Permission denied\n", a)
			return 1
		}
		f.Close()
	}
	return 0
}

func showmount(args []string) int {
	if len(args) != 2 || args[0] != "-e" {
		return die("showmount: unexpected %v", args)
	}
	if os.Getenv("STUB_SHOWMOUNT_FAIL") == "1" {
		fmt.Fprintf(os.Stderr, "clnt_create: RPC: Program not registered\n")
		return 1
	}
	fmt.Printf("Export list for %s:\n", args[1])
	root := filepath.Join(dir, "nasfs")
	filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && d.Name() == ".mounted" {
			fmt.Printf("%s 192.0.2.0/24\n", strings.TrimPrefix(filepath.Dir(p), root))
		}
		return nil
	})
	return 0
}
