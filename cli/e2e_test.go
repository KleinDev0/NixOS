package main

// End-to-end run against stubs (testdata/stub): fake ssh, pct, pvesh, pvesm,
// pass-cli emulate a two-node cluster. nixlxc runs as a real process on a
// pseudo-terminal, so hidden prompts, Ctrl-C and cleanup are exercised for
// real. Opt-in (needs bash, git, tar and a pty): NIXLXC_E2E=1 go test -run E2E

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

const (
	e2eViewer   = "pst_FAKEVIEWERTOKEN0123456789"
	e2eEditor   = "pst_FAKEEDITORTOKEN0123456789"
	e2ePreauth  = "hskey-auth-FAKEPREAUTHKEY0123456789"
	e2eAdminKey = "ssh-ed25519 AAAAC3FAKEADMINKEY0123456789 e2e"
	e2eNDKey    = "FAKE-ND-KEY-0123456789"
	e2eNewtID   = "FAKE-NEWT-ID-0123456789"
	e2eNewtSec  = "FAKE-NEWT-SECRET-0123456789"
	e2eDNSBase  = "FAKE-DNS-BASE.example.invalid"
)

// secretsForLeakCheck: values that must never appear in any argv. The
// Headscale URL is not here: it is passed to `tailscale up --login-server=`
// by design (not secret, only kept out of the repo).
var secretsForLeakCheck = []string{e2eViewer, e2eEditor, e2ePreauth, "AAAAC3FAKEADMINKEY", e2eNDKey, e2eNewtID, e2eNewtSec, "FAKE-DNS-BASE"}

// --- pty --------------------------------------------------------------------

func ioctl(fd, req, arg uintptr) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, req, arg); e != 0 {
		return e
	}
	return nil
}

func openPTY() (*os.File, *os.File, error) {
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, err
	}
	var unlock int32
	if err := ioctl(m.Fd(), syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); err != nil {
		return nil, nil, err
	}
	var n uint32
	if err := ioctl(m.Fd(), syscall.TIOCGPTN, uintptr(unsafe.Pointer(&n))); err != nil {
		return nil, nil, err
	}
	s, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, err
	}
	return m, s, nil
}

type session struct {
	t      *testing.T
	cmd    *exec.Cmd
	master *os.File
	mu     sync.Mutex
	buf    bytes.Buffer
	pos    int
	done   chan struct{}
	code   int
}

func (e *env) start(extraEnv []string, args ...string) *session {
	t := e.t
	t.Helper()
	m, s, err := openPTY()
	if err != nil {
		t.Fatalf("pty: %v", err)
	}
	cmd := exec.Command(e.bin, args...)
	cmd.Dir = e.repo
	cmd.Env = append(append([]string{}, e.env...), extraEnv...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = s, s, s
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s.Close()
	ss := &session{t: t, cmd: cmd, master: m, done: make(chan struct{})}
	go func() {
		b := make([]byte, 4096)
		for {
			n, err := m.Read(b)
			ss.mu.Lock()
			ss.buf.Write(b[:n])
			ss.mu.Unlock()
			if err != nil {
				break
			}
		}
		err := cmd.Wait()
		ss.code = 0
		if ee, ok := err.(*exec.ExitError); ok {
			ss.code = ee.ExitCode()
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				ss.code = 128 + int(ws.Signal())
			}
		}
		close(ss.done)
	}()
	return ss
}

func (s *session) output() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// expect waits until sub appears after the last match.
func (s *session) expect(sub string) {
	s.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		out := s.buf.String()
		s.mu.Unlock()
		if i := strings.Index(out[s.pos:], sub); i >= 0 {
			s.pos += i + len(sub)
			return
		}
		select {
		case <-s.done:
			out = s.output()
			if i := strings.Index(out[s.pos:], sub); i >= 0 {
				s.pos += i + len(sub)
				return
			}
			s.t.Fatalf("process exited (%d) before %q appeared. Output:\n%s", s.code, sub, out)
		case <-time.After(20 * time.Millisecond):
		}
	}
	s.t.Fatalf("timeout waiting for %q. Output:\n%s", sub, s.output())
}

func (s *session) send(line string) {
	if _, err := s.master.Write([]byte(line + "\n")); err != nil {
		s.t.Fatal(err)
	}
}

// echoOff reports whether the terminal currently has echo disabled.
func (s *session) echoOff() bool {
	var tio syscall.Termios
	if ioctl(s.master.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&tio))) != nil {
		return false
	}
	return tio.Lflag&syscall.ECHO == 0
}

// sendHidden waits for the hidden prompt (echo off) before typing, so the
// value is never echoed.
func (s *session) sendHidden(line string) {
	s.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !s.echoOff() {
		if time.Now().After(deadline) {
			s.t.Fatalf("echo never turned off for a hidden prompt. Output:\n%s", s.output())
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.send(line)
}

func (s *session) wait() int {
	s.t.Helper()
	select {
	case <-s.done:
	case <-time.After(60 * time.Second):
		s.cmd.Process.Kill()
		s.t.Fatalf("timeout waiting for exit. Output:\n%s", s.output())
	}
	s.master.Close()
	return s.code
}

// --- fixture ------------------------------------------------------------------

type env struct {
	t       *testing.T
	bin     string
	repo    string
	stub    string // STUB_DIR
	runBase string // XDG_RUNTIME_DIR for nixlxc
	env     []string
	outputs []string
}

func run(t *testing.T, dir string, name string, args ...string) string {
	t.Helper()
	c := exec.Command(name, args...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=e2e", "GIT_AUTHOR_EMAIL=e2e@example.invalid",
		"GIT_COMMITTER_NAME=e2e", "GIT_COMMITTER_EMAIL=e2e@example.invalid", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return string(out)
}

func setupEnv(t *testing.T) *env {
	if os.Getenv("NIXLXC_E2E") != "1" {
		t.Skip("set NIXLXC_E2E=1 to run the stub end-to-end test")
	}
	for _, p := range []string{"bash", "git", "tar"} {
		if _, err := exec.LookPath(p); err != nil {
			t.Skipf("needs %s", p)
		}
	}
	work := t.TempDir()
	e := &env{t: t, bin: filepath.Join(work, "nixlxc"), repo: filepath.Join(work, "repo"), stub: filepath.Join(work, "stub")}
	run(t, ".", "go", "build", "-o", e.bin, ".")
	binDir := filepath.Join(work, "bin")
	run(t, ".", "go", "build", "-o", filepath.Join(binDir, "stub"), "./testdata/stub")
	for _, n := range []string{"ssh", "pct", "pvesh", "pvesm", "pass-cli", "hostname", "mountpoint", "systemd-escape", "systemctl", "mount.nfs", "git"} {
		if err := os.Symlink("stub", filepath.Join(binDir, n)); err != nil {
			t.Fatal(err)
		}
	}
	realGit, _ := exec.LookPath("git")

	// RAM-backed base for nixlxc's private dir, so we can check it's emptied.
	base := os.Getenv("XDG_RUNTIME_DIR")
	if !ramBacked(base) {
		base = "/dev/shm"
	}
	rb, err := os.MkdirTemp(base, "nixlxc-e2e.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(rb) })
	e.runBase = rb

	// Fixture repo: the real hosts/ and secrets/, committed and pushed to a
	// local bare "origin".
	os.MkdirAll(e.repo, 0o755)
	for _, p := range []string{"flake.nix", "hosts", "secrets"} {
		run(t, ".", "cp", "-r", filepath.Join("..", p), e.repo)
	}
	run(t, work, realGit, "init", "-q", "--bare", "origin.git")
	run(t, e.repo, realGit, "init", "-q", "-b", "main")
	run(t, e.repo, realGit, "add", "-A")
	run(t, e.repo, realGit, "commit", "-q", "-m", "fixture")
	run(t, e.repo, realGit, "remote", "add", "origin", filepath.Join(work, "origin.git"))
	run(t, e.repo, realGit, "push", "-q", "origin", "main")

	// Settings file.
	cfgDir := filepath.Join(work, "config", "nixlxc")
	os.MkdirAll(cfgDir, 0o700)
	os.WriteFile(filepath.Join(cfgDir, "config"), []byte("PVE_HOST=pve-entry\nNAS_SERVER=192.0.2.5\nNAS_EXPORT_BASE=/mnt/tank/data\nNAS_PATH_NAVIDROME=/mnt/tank/media/music\nNAS_PATH_OLDAPP=/mnt/tank/old\n"), 0o600)

	// Cluster: headscale already runs on pve2 and is on the tailnet.
	os.MkdirAll(e.stub, 0o700)
	writeJSONFile(t, filepath.Join(e.stub, "cts", "100.json"), map[string]any{"vmid": 100, "name": "headscale", "node": "pve2", "status": "running"})
	writeFile(t, filepath.Join(e.stub, "ctfs", "100", "var/lib/secrets/headscale.env"), "HEADSCALE_SERVER_URL=https://hs.example.invalid\nHEADSCALE_DNS_BASE_DOMAIN="+e2eDNSBase+"\n")
	writeFile(t, filepath.Join(e.stub, "ts", "100"), "Running")
	// NAS mounted with marker on pve1 (immich, navidrome).
	for _, app := range []string{"immich", "navidrome"} {
		writeFile(t, filepath.Join(e.stub, "nodes", "pve1", "nas", app, ".mounted"), "")
		writeFile(t, filepath.Join(e.stub, "nodes", "pve1", "nas", app, ".nas"), "")
	}
	writeFile(t, filepath.Join(e.stub, "nodes", "pve1", "tun", "tun"), "")
	writeFile(t, filepath.Join(e.stub, "nodes", "pve2", "tun", "tun"), "")
	// Vault: NEWT_SECRET is missing on purpose.
	item := func(id, title string, fields ...string) {
		var fs []map[string]string
		for i := 0; i < len(fields); i += 2 {
			fs = append(fs, map[string]string{"name": fields[i], "type": "hidden", "value": fields[i+1]})
		}
		writeJSONFile(t, filepath.Join(e.stub, "vault", id+".json"), map[string]any{"id": id, "title": title, "vault": "PassCLI", "share_id": "share-1", "fields": fs})
	}
	item("item-1", "admin-ssh", "ADMIN_SSH_KEY", e2eAdminKey)
	item("item-2", "music-navidrome", "ND_PASSWORDENCRYPTIONKEY", e2eNDKey)
	item("item-3", "headscale-headscale", "HEADSCALE_SERVER_URL", "https://hs.example.invalid", "HEADSCALE_DNS_BASE_DOMAIN", e2eDNSBase)
	item("item-4", "headscale-newt", "PANGOLIN_ENDPOINT", "https://pg.example.invalid", "NEWT_ID", e2eNewtID)

	e.env = []string{
		"PATH=" + binDir + ":" + os.Getenv("PATH"),
		"HOME=" + work,
		"TERM=dumb",
		"XDG_CONFIG_HOME=" + filepath.Join(work, "config"),
		"XDG_RUNTIME_DIR=" + rb,
		"STUB_DIR=" + e.stub,
		"STUB_REAL_GIT=" + realGit,
		"STUB_ENTRY_ALIAS=pve-entry",
		"STUB_ENTRY_NODE=pve1",
		"GIT_CONFIG_GLOBAL=/dev/null",
	}
	writeJSONFile(t, filepath.Join(e.stub, "stubcfg.json"), map[string]string{"viewer": e2eViewer, "editor": e2eEditor, "preauth": e2ePreauth})
	return e
}

func writeFile(t *testing.T, p, s string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(p), 0o700)
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeJSONFile(t *testing.T, p string, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	writeFile(t, p, string(b))
}

// afterRun: no private dir, no node temp file and no SSH master may remain.
func (e *env) afterRun(s *session) {
	e.t.Helper()
	e.outputs = append(e.outputs, s.output())
	if ents, _ := os.ReadDir(e.runBase); len(ents) > 0 {
		e.t.Errorf("private dir left behind in %s: %v", e.runBase, ents)
	}
	for _, n := range []string{"pve1", "pve2"} {
		for _, d := range []string{"shm", "tmp"} {
			if ents, _ := os.ReadDir(filepath.Join(e.stub, "nodes", n, d)); len(ents) > 0 {
				e.t.Errorf("temp file left on %s:/%s: %v", n, d, ents)
			}
		}
	}
	if ents, _ := os.ReadDir(filepath.Join(e.stub, "masters")); len(ents) > 0 {
		e.t.Errorf("SSH control master still open for %v", ents)
	}
}

// lineWith: the first output line containing sub.
func lineWith(out, sub string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, sub) {
			return l
		}
	}
	return ""
}

func (e *env) ctExecs() []map[string]string {
	f, err := os.Open(filepath.Join(e.stub, "ctexec.log"))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []map[string]string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var m map[string]string
		json.Unmarshal(sc.Bytes(), &m)
		out = append(out, m)
	}
	return out
}

func readFile(t *testing.T, p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return string(b)
}

func mustContain(t *testing.T, s string, subs ...string) {
	t.Helper()
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			t.Errorf("missing %q in:\n%s", sub, s)
		}
	}
}

// --- the test -------------------------------------------------------------------

func TestE2E(t *testing.T) {
	e := setupEnv(t)

	t.Run("status", func(t *testing.T) {
		e.t = t
		s := e.start(nil, "status")
		if c := s.wait(); c != 0 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		out := s.output()
		mustContain(t, out, "pve1 (online, entry)", "pve2 (online)", "pve3 (OFFLINE)")
		// Column widths are cosmetic: compare the fields of each row.
		row := func(h string) string { return strings.Join(strings.Fields(lineWith(out, "    "+h+" ")), " ") }
		for h, want := range map[string]string{"headscale": "headscale 100 pve2 running", "immich": "immich - - not deployed", "music": "music - - not deployed"} {
			if got := row(h); got != want {
				t.Errorf("status row %q, want %q", got, want)
			}
		}
		e.afterRun(s)
	})

	t.Run("unknown host key", func(t *testing.T) {
		e.t = t
		s := e.start([]string{"STUB_UNKNOWN_HOSTKEY=pve1"}, "status")
		if c := s.wait(); c != 1 {
			t.Fatalf("exit %d", c)
		}
		mustContain(t, s.output(), "was not accepted, so nothing was sent to it", "ssh root@pve-entry")
		e.afterRun(s)
	})

	t.Run("deploy existing host is skipped", func(t *testing.T) {
		e.t = t
		s := e.start(nil, "deploy", "headscale")
		if c := s.wait(); c != 0 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		mustContain(t, s.output(), "headscale is already deployed as container 100 on pve2 (running), so it's skipped", "nothing to deploy")
		e.afterRun(s)
	})

	t.Run("deploy music (public repo, admin key OK, joins tailnet)", func(t *testing.T) {
		e.t = t
		s := e.start([]string{"STUB_PUBLIC=1"}, "deploy", "music")
		s.expect("Deploy music on pve1? [y/N]")
		s.send("y")
		s.expect("--vault-name PassCLI --role viewer")
		s.expect("access token, viewer role (hidden):")
		s.sendHidden(e2eViewer)
		s.expect("music: done, container 101 on pve1")
		if c := s.wait(); c != 0 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		args := readFile(t, filepath.Join(e.stub, "created", "101.json"))
		mustContain(t, args, `"--ostype","unmanaged","--unprivileged","1","--features","nesting=1"`,
			`"--net0","name=eth0,bridge=vmbr0,ip=dhcp"`, `"--cmode","console","--dev0","/dev/net/tun"`,
			`"--mp0","/mnt/nas/navidrome,mp=/srv/music,ro=1,shared=1"`, `"--rootfs","local-lvm:16"`)
		rev := strings.TrimSpace(run(t, e.repo, "git", "rev-parse", "HEAD"))
		if got := readFile(t, filepath.Join(e.stub, "ctfs", "101", "rebuilt-from")); got != "github:KleinDev0/NixOS/"+rev+"#music" {
			t.Errorf("rebuilt from %q", got)
		}
		if got := readFile(t, filepath.Join(e.stub, "ctfs", "101", "var/lib/secrets/navidrome.env")); got != "ND_PASSWORDENCRYPTIONKEY="+e2eNDKey+"\n" {
			t.Errorf("navidrome.env = %q", got)
		}
		mustContain(t, readFile(t, filepath.Join(e.stub, "ctfs", "101", "var/lib/secrets/admin-ssh.env")), "ADMIN_SSH_KEY="+e2eAdminKey)
		if _, err := os.Stat(filepath.Join(e.stub, "ctfs", "101", "var/lib/secrets/tailscale-authkey")); err == nil {
			t.Error("pre-auth key file left in the container")
		}
		if readFile(t, filepath.Join(e.stub, "ts", "101")) != "Running" {
			t.Error("not joined")
		}
		mustContain(t, s.output(), "rebuild source: github", "joined the tailnet as music.tailnet.invalid.")
		e.afterRun(s)
	})

	t.Run("deploy immich (private repo, admin key gate fails)", func(t *testing.T) {
		e.t = t
		s := e.start([]string{"STUB_PUBLIC=0", "STUB_ADMIN_FAIL=1"}, "deploy", "immich")
		s.expect("Deploy immich on pve1? [y/N]")
		s.send("yes")
		s.expect("(hidden):")
		s.sendHidden(e2eViewer)
		s.expect("the admin SSH key is NOT installed")
		if c := s.wait(); c != 1 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		mustContain(t, s.output(), "rebuild source: local (path:/root/nixos-configs)", "Container 102 is left running", "nixlxc secrets fix common")
		ct := readFile(t, filepath.Join(e.stub, "cts", "102.json"))
		mustContain(t, ct, `"status":"running"`)
		if got := readFile(t, filepath.Join(e.stub, "ctfs", "102", "rebuilt-from")); got != "path:/root/nixos-configs#immich" {
			t.Errorf("rebuilt from %q", got)
		}
		if _, err := os.Stat(filepath.Join(e.stub, "ts", "102")); err == nil {
			t.Error("joined the tailnet despite the failed admin key gate")
		}
		e.afterRun(s)
	})

	t.Run("deploy refuses a missing NAS marker on the target node", func(t *testing.T) {
		e.t = t
		// immich exists now; pretend a fresh deploy of music on pve2, where nothing is mounted.
		os.Remove(filepath.Join(e.stub, "cts", "101.json"))
		defer writeJSONFile(t, filepath.Join(e.stub, "cts", "101.json"), map[string]any{"vmid": 101, "name": "music", "node": "pve1", "status": "running"})
		s := e.start([]string{"STUB_PUBLIC=1"}, "deploy", "--node", "pve2", "music")
		if c := s.wait(); c != 1 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		mustContain(t, s.output(), "/mnt/nas/navidrome is not mounted on pve2")
		if strings.Contains(s.output(), "hidden") {
			t.Error("asked for a token before the preflight passed")
		}
		e.afterRun(s)
	})

	t.Run("secrets audit with a missing field", func(t *testing.T) {
		e.t = t
		s := e.start(nil, "secrets", "audit", "headscale")
		s.expect("(hidden):")
		s.sendHidden(e2eViewer)
		if c := s.wait(); c != 1 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		out := s.output()
		mustContain(t, out, "PassCLI/headscale-newt", "PassCLI/admin-ssh", "some items need attention")
		mustContain(t, lineWith(out, "NEWT_SECRET"), "missing or empty")
		mustContain(t, lineWith(out, "NEWT_ID"), "OK")
		mustContain(t, lineWith(out, "HEADSCALE_DNS_BASE_DOMAIN"), "OK")
		e.afterRun(s)
	})

	t.Run("secrets fix fills the missing field", func(t *testing.T) {
		e.t = t
		s := e.start(nil, "secrets", "fix", "headscale")
		s.expect("--role editor")
		s.expect("(hidden):")
		s.sendHidden(e2eEditor)
		s.expect("Get it: Same Pangolin screen")
		s.expect("NEWT_SECRET (hidden):")
		s.sendHidden(e2eNewtSec)
		s.expect("NEWT_SECRET once more, to confirm (hidden):")
		s.sendHidden(e2eNewtSec)
		s.expect("PERMANENTLY deleted. [y/N]")
		s.send("y")
		s.expect("PassCLI/headscale-newt: saved and verified")
		if c := s.wait(); c != 0 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		if _, err := os.Stat(filepath.Join(e.stub, "vault", "item-4.json")); err == nil {
			t.Error("old item not deleted")
		}
		e.afterRun(s)

		s = e.start(nil, "secrets", "audit", "all")
		s.expect("(hidden):")
		s.sendHidden(e2eViewer)
		if c := s.wait(); c != 0 {
			t.Fatalf("audit after fix: exit %d\n%s", c, s.output())
		}
		mustContain(t, s.output(), "all items OK")
		e.afterRun(s)
	})

	t.Run("secrets update with :gen", func(t *testing.T) {
		e.t = t
		s := e.start(nil, "secrets", "update", "music", "navidrome")
		s.expect("(hidden):")
		s.sendHidden(e2eEditor)
		s.expect("Type :gen to have a random value generated")
		s.expect("Press Enter to keep the current value.")
		s.sendHidden(":gen")
		s.expect("generated")
		s.expect("[y/N]")
		s.send("y")
		s.expect("saved and verified")
		if c := s.wait(); c != 0 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		e.afterRun(s)
	})

	t.Run("rotate music", func(t *testing.T) {
		e.t = t
		s := e.start(nil, "rotate", "music")
		s.expect("(hidden):")
		s.sendHidden(e2eViewer)
		s.expect("done: rotated navidrome admin-ssh on music (container 101)")
		if c := s.wait(); c != 0 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		mustContain(t, s.output(), "restarting navidrome.service", "restarting admin-ssh.service")
		// The generated key from the previous step is what landed.
		nd := readFile(t, filepath.Join(e.stub, "ctfs", "101", "var/lib/secrets/navidrome.env"))
		if nd == "ND_PASSWORDENCRYPTIONKEY="+e2eNDKey+"\n" || len(nd) < 40 {
			t.Errorf("rotated value not the generated one: %d bytes", len(nd))
		}
		e.afterRun(s)
	})

	t.Run("join --force music (mint)", func(t *testing.T) {
		e.t = t
		before := len(strings.Split(strings.TrimSpace(readFile(t, filepath.Join(e.stub, "mints.log"))), "\n"))
		s := e.start(nil, "join", "--force", "music")
		s.expect("joined the tailnet as music.tailnet.invalid.")
		if c := s.wait(); c != 0 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		mustContain(t, s.output(), "logging out of the tailnet first (--force)")
		after := len(strings.Split(strings.TrimSpace(readFile(t, filepath.Join(e.stub, "mints.log"))), "\n"))
		if after != before+1 {
			t.Errorf("mints: %d -> %d", before, after)
		}
		e.afterRun(s)
	})

	t.Run("nas --check", func(t *testing.T) {
		e.t = t
		s := e.start(nil, "nas", "--check")
		if c := s.wait(); c != 0 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		out := s.output()
		mustContain(t, out, "NAS datasets (NFS options nfsvers=4,hard,noatime):",
			"immich       192.0.2.5:/mnt/tank/data/immich  (default)",
			"navidrome    192.0.2.5:/mnt/tank/media/music  (custom)",
			"NAS_PATH_OLDAPP in your settings is for an app no host uses",
			"pve1:", "immich         mounted, marker OK", "pve2:", "NOT MOUNTED", "pve3 is offline")
		if strings.Contains(out, "/<app>") {
			t.Error("header still shows a single <base>/<app> source")
		}
		e.afterRun(s)
	})

	t.Run("nas install writes per-app What=", func(t *testing.T) {
		e.t = t
		s := e.start(nil, "nas")
		s.expect("Install and mount on pve1, pve2? [y/N]")
		s.send("y")
		if c := s.wait(); c != 0 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		for _, n := range []string{"pve1", "pve2"} {
			units, _ := filepath.Glob(filepath.Join(e.stub, "nodes", n, "systemd", "*.mount"))
			var whats []string
			for _, u := range units {
				for _, l := range strings.Split(readFile(t, u), "\n") {
					if strings.HasPrefix(l, "What=") {
						whats = append(whats, l)
					}
				}
			}
			sort.Strings(whats)
			want := []string{"What=192.0.2.5:/mnt/tank/data/immich", "What=192.0.2.5:/mnt/tank/media/music"}
			if strings.Join(whats, "\n") != strings.Join(want, "\n") {
				t.Errorf("%s: units have %v, want %v", n, whats, want)
			}
			if left, _ := filepath.Glob(filepath.Join(e.stub, "nodes", n, "systemd", "*.new")); len(left) > 0 {
				t.Errorf("%s: .new unit files left: %v", n, left)
			}
		}
		e.afterRun(s)
	})

	t.Run("settings: custom NAS path, then reset", func(t *testing.T) {
		e.t = t
		s := e.start(nil, "setup")
		s.expect("Proxmox entry node")
		s.send("") // keep
		s.expect("NAS address")
		s.send("")
		s.expect("NAS export base path")
		s.send("")
		s.expect("NFS mount options")
		s.send("")
		s.expect("/mnt/tank/media/music  (custom)")
		s.expect("App (Enter = done)")
		s.send("1") // immich: default -> custom
		s.expect("Export path for immich")
		s.send("/mnt/tank/photos")
		s.expect("/mnt/tank/photos  (custom)")
		s.expect("App (Enter = done)")
		s.send("2") // navidrome: custom -> reset
		s.expect("Reset to default")
		s.send("2")
		s.expect("/mnt/tank/data/navidrome  (default)")
		s.expect("App (Enter = done)")
		s.send("")
		s.expect("Save these settings? [y/N]")
		s.send("y")
		s.expect("Test the SSH connection")
		s.send("n")
		if c := s.wait(); c != 0 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		cfg := readFile(t, filepath.Join(filepath.Dir(e.repo), "config", "nixlxc", "config"))
		mustContain(t, cfg, "NAS_PATH_IMMICH=/mnt/tank/photos\n", "NAS_PATH_OLDAPP=/mnt/tank/old\n")
		if strings.Contains(cfg, "NAS_PATH_NAVIDROME") {
			t.Error("navidrome override not reset")
		}
		if p := os.Getenv("NIXLXC_E2E_SETTINGS_TRANSCRIPT"); p != "" {
			os.WriteFile(p, []byte(s.output()), 0o600)
		}
		e.afterRun(s)
	})

	t.Run("Ctrl-C at the token prompt cleans up", func(t *testing.T) {
		e.t = t
		s := e.start(nil, "secrets", "audit", "music")
		s.expect("(hidden):")
		for !s.echoOff() {
			time.Sleep(10 * time.Millisecond)
		}
		s.master.Write([]byte{3}) // ^C through the terminal: SIGINT
		code := s.wait()
		if code != 130 {
			t.Errorf("exit %d after Ctrl-C\n%s", code, s.output())
		}
		e.afterRun(s)
	})

	t.Run("SIGTERM at the token prompt cleans up", func(t *testing.T) {
		e.t = t
		s := e.start(nil, "rotate", "music")
		s.expect("(hidden):")
		for !s.echoOff() {
			time.Sleep(10 * time.Millisecond)
		}
		s.cmd.Process.Signal(syscall.SIGTERM)
		if code := s.wait(); code != 143 {
			t.Errorf("exit %d after SIGTERM\n%s", code, s.output())
		}
		e.afterRun(s)
	})

	t.Run("guided menu", func(t *testing.T) {
		e.t = t
		s := e.start(nil)
		s.expect("Enter a number, or q to quit:")
		s.send("1")
		s.expect("Press Enter to return to the menu.")
		s.send("")
		s.expect("Enter a number, or q to quit:")
		s.send("2")
		s.expect("everything is already deployed, so there's nothing to do")
		s.expect("Press Enter to return to the menu.")
		s.send("")
		s.expect("Enter a number, or q to quit:")
		s.send("3")
		s.expect("Enter a number, press Enter to go back, or q to quit:")
		s.send("4") // music
		s.expect("Enter a number, press Enter to go back, or q to quit:")
		s.send("1") // check only
		s.expect("(hidden):")
		s.sendHidden(e2eViewer)
		s.expect("all items OK")
		s.expect("Press Enter to return to the menu.")
		s.send("")
		s.expect("Enter a number, or q to quit:")
		s.send("q")
		if c := s.wait(); c != 0 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		if p := os.Getenv("NIXLXC_E2E_TRANSCRIPT"); p != "" {
			os.WriteFile(p, []byte(s.output()), 0o600)
		}
		e.afterRun(s)
	})

	// No secret may ever appear in a logged argv, or in any terminal output.
	e.t = t
	argv := readFile(t, filepath.Join(e.stub, "argv.log"))
	transcript := strings.Join(e.outputs, "\n")
	vault, _ := filepath.Glob(filepath.Join(e.stub, "vault", "*.json"))
	leak := append([]string{}, secretsForLeakCheck...)
	for _, p := range vault { // includes the generated navidrome key
		var it struct{ Fields []struct{ Value string } }
		json.Unmarshal([]byte(readFile(t, p)), &it)
		for _, f := range it.Fields {
			if len(f.Value) >= 16 && !strings.HasPrefix(f.Value, "https://") {
				leak = append(leak, f.Value)
			}
		}
	}
	for _, sec := range leak {
		if strings.Contains(argv, sec) {
			t.Errorf("secret %q appears in a logged argv", sec)
		}
		if strings.Contains(transcript, sec) {
			t.Errorf("secret %q appears in terminal output", sec)
		}
	}
	// The token is only ever in the environment of `pass-cli login`.
	envLog, _ := os.Open(filepath.Join(e.stub, "env.log"))
	defer envLog.Close()
	sc := bufio.NewScanner(envLog)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	logins := 0
	for sc.Scan() {
		line := sc.Text()
		var rec struct {
			Prog string
			Argv []string
		}
		json.Unmarshal([]byte(line), &rec)
		hasTok := strings.Contains(line, e2eViewer) || strings.Contains(line, e2eEditor)
		isLogin := rec.Prog == "pass-cli" && len(rec.Argv) == 1 && rec.Argv[0] == "login"
		if isLogin && hasTok {
			logins++
		}
		if hasTok && !isLogin {
			t.Errorf("token in the environment of %s %v", rec.Prog, rec.Argv)
		}
		for _, sec := range leak[2:] {
			if strings.Contains(line, sec) {
				t.Errorf("secret %q in the environment of %s %v", sec, rec.Prog, rec.Argv)
			}
		}
	}
	if logins == 0 {
		t.Error("no pass-cli login with a token seen")
	}
	t.Logf("checked %d argv lines, %d logins, %d secret strings", strings.Count(argv, "\n"), logins, len(leak))
}
