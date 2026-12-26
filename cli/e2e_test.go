package main

// End-to-end run against stubs (testdata/stub): fake ssh, pct, pvesh, pvesm,
// pass-cli emulate a two-node cluster. nixlxc runs as a real process on a
// pseudo-terminal, so hidden prompts, Ctrl-C and cleanup are exercised for
// real. Opt-in (needs bash, git, tar and a pty): NIXLXC_E2E=1 go test -run E2E

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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
	e2eExtra    = "FAKE-extra-password-0123"
	e2ePreauth  = "hskey-auth-FAKEPREAUTHKEY0123456789"
	e2eAdminKey = "ssh-ed25519 AAAAC3FAKEADMINKEY0123456789 e2e"
	e2eNDKey    = "FAKE-ND-KEY-0123456789"
	e2eNewtID   = "FAKE-NEWT-ID-0123456789"
	e2eNewtSec  = "FAKE-NEWT-SECRET-0123456789"
	e2eDNSBase  = "FAKE-DNS-BASE.example.invalid"
	// The Proxmox API token (testBackendAPI).
	e2eAPITokenID = "nixlxc@pve!dashboard"
	e2eAPISecret  = "fa4e0000-1111-4222-8333-0123456789ab"
)

// secretsForLeakCheck: values that must never appear in any argv. The
// Headscale URL is not here: it is passed to `tailscale up --login-server=`
// by design (not secret, only kept out of the repo).
var secretsForLeakCheck = []string{e2eViewer, e2eEditor, e2eExtra, e2ePreauth, "AAAAC3FAKEADMINKEY", e2eNDKey, e2eNewtID, e2eNewtSec, "FAKE-DNS-BASE", e2eAPISecret}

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
	// scr replays the output, for the dashboard (nil in line mode).
	scr *vscreen
}

func (e *env) start(extraEnv []string, args ...string) *session {
	e.t.Helper()
	return e.launch(nil, extraEnv, args...)
}

// Size of the pty the dashboard runs on.
const uiW, uiH = 100, 30

// startUI runs nixlxc on a 100x30 pty whose output is replayed on a screen
// model, for the dashboard.
func (e *env) startUI(extraEnv []string, args ...string) *session {
	e.t.Helper()
	env := append([]string{"TERM=xterm-256color"}, extraEnv...)
	return e.launch(newVScreen(uiW, uiH), env, args...)
}

func (e *env) launch(scr *vscreen, extraEnv []string, args ...string) *session {
	t := e.t
	t.Helper()
	m, s, err := openPTY()
	if err != nil {
		t.Fatalf("pty: %v", err)
	}
	if scr != nil {
		ws := [4]uint16{uiH, uiW, 0, 0}
		if err := ioctl(s.Fd(), syscall.TIOCSWINSZ, uintptr(unsafe.Pointer(&ws))); err != nil {
			t.Fatalf("pty size: %v", err)
		}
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
	ss := &session{t: t, cmd: cmd, master: m, done: make(chan struct{}), scr: scr}
	go func() {
		b := make([]byte, 4096)
		for {
			n, err := m.Read(b)
			ss.mu.Lock()
			ss.buf.Write(b[:n])
			if ss.scr != nil {
				ss.scr.write(b[:n])
			}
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
	// A test that fails half-way leaves its nixlxc running. Stop it, or its
	// private directory fails every later test as well.
	t.Cleanup(func() {
		select {
		case <-ss.done:
			return
		default:
		}
		cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-ss.done:
		case <-time.After(10 * time.Second):
			cmd.Process.Kill()
		}
	})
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
	binDir := filepath.Join(work, "bin")
	run(t, ".", "go", "build", "-o", filepath.Join(binDir, "stub"), "./testdata/stub")
	for _, n := range []string{"ssh", "pct", "pvesh", "pvesm", "vzdump", "nix", "nix-store", "pass-cli", "hostname", "mountpoint", "systemd-escape", "systemctl", "mount.nfs", "git", "findmnt", "touch", "showmount"} {
		if err := os.Symlink("stub", filepath.Join(binDir, n)); err != nil {
			t.Fatal(err)
		}
	}
	realGit, _ := exec.LookPath("git")

	// RAM-backed base for nixlxc's private dir, so we can check it's emptied.
	// It stands in for /dev/shm as well.
	rb, err := os.MkdirTemp(shmDir, "e2e.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(rb) })
	e.runBase = rb
	run(t, ".", "go", "build", "-ldflags", "-X main.shmDir="+rb, "-o", e.bin, ".")

	// Fixture repo: the real hosts/ and secrets/, committed and pushed to a
	// local bare "origin".
	os.MkdirAll(e.repo, 0o755)
	for _, p := range []string{"flake.nix", "hosts", "secrets", repoSourceFile} {
		run(t, ".", "cp", "-r", filepath.Join("..", p), e.repo)
	}
	// Always the same hosts, so that adding one to the repo changes no test.
	for _, d := range []string{"hosts", "secrets"} {
		ents, _ := os.ReadDir(filepath.Join(e.repo, d))
		for _, x := range ents {
			if !contains([]string{"ca", "headscale", "immich", "music", templateHost, commonTarget}, x.Name()) {
				os.RemoveAll(filepath.Join(e.repo, d, x.Name()))
			}
		}
	}
	// The fixture NAS has two datasets; headscale's nightly copy is a third.
	hc := filepath.Join(e.repo, "hosts", "headscale", "container.conf")
	writeFile(t, hc, strings.Replace(readFile(t, hc), "\nMP0=", "\n#MP0=", 1))
	// The names and ports set on the real hosts would show up in the forms.
	mc := filepath.Join(e.repo, "hosts", "music", "container.conf")
	writeFile(t, mc, regexp.MustCompile(`(?m)^(TAILNET_NAME|WEB_PORT)=.*\n`).ReplaceAllString(readFile(t, mc), ""))
	// The certificates' setup is done up to its third step: the network, the
	// keys and the public certificates are there, and pushed. The CA itself
	// is not deployed.
	writeFile(t, filepath.Join(e.repo, tlsSettingsFile), readFile(t, filepath.Join("..", tlsSettingsFile)))
	tls, err := (&Repo{Root: e.repo}).tlsSettings()
	if err != nil {
		t.Fatal(err)
	}
	keys, err := newCAKeys(tls.Domain, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(e.repo, rootPEMFile), string(certPEM(keys.rootCert)))
	writeFile(t, filepath.Join(e.repo, rootDERFile), string(keys.rootCert.Raw))
	writeFile(t, filepath.Join(e.repo, intermediateFile), string(certPEM(keys.intCert)))
	caKey, err := encodeKey(keys.intKey)
	if err != nil {
		t.Fatal(err)
	}
	writeJSONFile(t, filepath.Join(e.stub, "sdn.json"), map[string]any{"applied": true,
		"zones": []any{map[string]any{"zone": tls.Zone, "type": "vxlan", "mtu": tls.MTU, "peers": "192.0.2.11,192.0.2.12,192.0.2.13"}},
		"vnets": []any{map[string]any{"vnet": tls.Bridge, "zone": tls.Zone, "tag": tls.Tag}}})
	for _, n := range []string{"pve1", "pve2"} {
		os.MkdirAll(filepath.Join(e.stub, "nodes", n, "net", tls.Bridge), 0o700)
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
	// The NAS exports both datasets, each with its marker; pve1 has them
	// mounted (a symlink into the NAS, see the stub), pve2 has nothing.
	for app, export := range map[string]string{"immich": "/mnt/tank/data/immich", "navidrome": "/mnt/tank/media/music"} {
		nas := filepath.Join(e.stub, "nasfs", export)
		writeFile(t, filepath.Join(nas, ".mounted"), "192.0.2.5:"+export+" nfs4")
		writeFile(t, filepath.Join(nas, ".nas"), "")
		os.MkdirAll(filepath.Join(e.stub, "nodes", "pve1", "nas"), 0o700)
		if err := os.Symlink(nas, filepath.Join(e.stub, "nodes", "pve1", "nas", app)); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(e.stub, "nodes", "pve1", "tun", "tun"), "")
	writeFile(t, filepath.Join(e.stub, "nodes", "pve2", "tun", "tun"), "")
	for _, n := range []string{"pve1", "pve2"} {
		writeFile(t, filepath.Join(e.stub, "nodes", n, "vz", baseImageFile), "image")
	}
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
	item("item-3", "headscale-headscale", "HEADSCALE_SERVER_URL", "https://hs.example.invalid", "HEADSCALE_DNS_BASE_DOMAIN", e2eDNSBase,
		"HEADSCALE_OIDC_ISSUER", "https://login.example.invalid/application/o/headscale/", "HEADSCALE_OIDC_CLIENT_ID", "e2e-client", "HEADSCALE_OIDC_CLIENT_SECRET", "e2e-client-secret")
	item("item-5", "ca-step-ca-keys", intKeyField, caKey)
	item("item-4", "headscale-newt", "PANGOLIN_ENDPOINT", "https://pg.example.invalid", "NEWT_ID", e2eNewtID)

	e.env = []string{
		"PATH=" + binDir + ":" + os.Getenv("PATH"),
		"HOME=" + work,
		"TERM=dumb",
		"XDG_CONFIG_HOME=" + filepath.Join(work, "config"),
		"XDG_RUNTIME_DIR=" + rb,
		"STUB_DIR=" + e.stub,
		"STUB_REPO=" + e.repo,
		"STUB_REAL_GIT=" + realGit,
		"STUB_ENTRY_ALIAS=pve-entry",
		"STUB_ENTRY_NODE=pve1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=e2e", "GIT_AUTHOR_EMAIL=e2e@users.noreply.github.com",
		"GIT_COMMITTER_NAME=e2e", "GIT_COMMITTER_EMAIL=e2e@users.noreply.github.com",
	}
	writeJSONFile(t, filepath.Join(e.stub, "stubcfg.json"), map[string]string{"viewer": e2eViewer, "editor": e2eEditor, "preauth": e2ePreauth, "extra": e2eExtra})
	return e
}

func writeFile(t *testing.T, p, s string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(p), 0o700)
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readJSONFile(t *testing.T, p string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(readFile(t, p)), v); err != nil {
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
		for h, want := range map[string]string{"ca": "ca - - not deployed", "headscale": "headscale 100 pve2 running", "immich": "immich - - not deployed", "music": "music - - not deployed"} {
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
			`"--net0","name=eth0,bridge=vmbr0,ip=dhcp"`, `"--cmode","shell","--dev0","/dev/net/tun"`,
			`"--mp0","/mnt/nas/navidrome,mp=/srv/music,ro=1,shared=1"`, `"--rootfs","local-lvm:8"`,
			`"--net1","name=eth1,bridge=certnet,ip=manual,mtu=1450"`)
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

	t.Run("deploy uncommitted changes: built from the files on disk", func(t *testing.T) {
		e.t = t
		ct101 := filepath.Join(e.stub, "cts", "101.json")
		saved := readFile(t, ct101)
		os.Remove(ct101)
		f := filepath.Join(e.repo, "hosts", "music", "default.nix")
		orig := readFile(t, f)
		writeFile(t, f, orig+"# not committed\n")
		status := run(t, e.repo, "git", "status", "--porcelain")
		run(t, e.repo, "git", "remote", "set-head", "origin", "main")
		s := e.start([]string{"STUB_PUBLIC=1"}, "deploy", "music")
		s.expect("Deploy music on pve1? [y/N]")
		s.send("y")
		s.expect("(hidden):")
		s.sendHidden(e2eViewer)
		if c := s.wait(); c != 0 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		out := strings.Join(strings.Fields(s.output()), " ")
		mustContain(t, out, "Because it has changes that are not committed", "ot the same on GitHub: hosts/music/default.nix. The nightly upgrade undoes", "rebuild source: local")
		if got := readFile(t, filepath.Join(e.stub, "ctfs", "103", "rebuilt-from")); got != "path:/root/nixos-configs#music" {
			t.Errorf("rebuilt from %q", got)
		}
		mustContain(t, readFile(t, filepath.Join(e.stub, "ctfs", "103", "root/nixos-configs/hosts/music/default.nix")), "# not committed")
		os.Remove(filepath.Join(e.stub, "cts", "103.json"))
		// The checkout is as it was: nothing committed, stashed or staged.
		if got := run(t, e.repo, "git", "status", "--porcelain"); got != status {
			t.Errorf("git status changed from %q to %q", status, got)
		}
		if got := run(t, e.repo, "git", "stash", "list"); got != "" {
			t.Errorf("stash: %q", got)
		}
		writeFile(t, f, orig)
		writeFile(t, ct101, saved)
		e.afterRun(s)
	})

	t.Run("deploy without the base image on the node: built and uploaded", func(t *testing.T) {
		e.t = t
		ct101 := filepath.Join(e.stub, "cts", "101.json")
		saved := readFile(t, ct101)
		os.Remove(ct101)
		defer writeFile(t, ct101, saved)
		defer os.Remove(filepath.Join(e.stub, "cts", "103.json"))
		img := filepath.Join(e.stub, "nodes", "pve1", "vz", baseImageFile)
		os.Remove(img)
		s := e.start([]string{"STUB_PUBLIC=1"}, "deploy", "music")
		s.expect("Build the base image and upload it")
		s.expect("Deploy music on pve1? [y/N]")
		s.send("y")
		s.expect("(hidden):")
		s.sendHidden(e2eViewer)
		if c := s.wait(); c != 0 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		mustContain(t, s.output(), "Uploading the base image to pve1", "75% sent", "the base image is on pve1 now", "music: done, container 103 on pve1")
		if got, want := readFile(t, img), readFile(t, filepath.Join(e.stub, "nixout", "tarball", "nixos-image-stub.tar.xz")); got != want {
			t.Errorf("uploaded %d bytes, want %d", len(got), len(want))
		}
		if left, _ := filepath.Glob(img + ".*"); len(left) > 0 {
			t.Errorf("temporary files left: %v", left)
		}
		e.afterRun(s)
	})

	t.Run("deploy names a missing storage and bridge before anything is created", func(t *testing.T) {
		e.t = t
		ct101 := filepath.Join(e.stub, "cts", "101.json")
		saved := readFile(t, ct101)
		os.Remove(ct101)
		defer writeFile(t, ct101, saved)
		f := filepath.Join(e.repo, "hosts", "music", "container.conf")
		orig := readFile(t, f)
		writeFile(t, f, orig+"BRIDGE=vmbr7\n")
		defer writeFile(t, f, orig)
		s := e.start([]string{"STUB_PUBLIC=1", "STUB_STORE=tank"}, "deploy", "music")
		if c := s.wait(); c != 1 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		mustContain(t, strings.Join(strings.Fields(s.output()), " "), "no active storage called local-lvm", "to one it has: tank.", "no network bridge called vmbr7")
		e.afterRun(s)
	})

	t.Run("deploy when the URL leads to another Headscale: a key is asked for first", func(t *testing.T) {
		e.t = t
		ct101 := filepath.Join(e.stub, "cts", "101.json")
		saved := readFile(t, ct101)
		os.Remove(ct101)
		defer writeFile(t, ct101, saved)
		defer os.Remove(filepath.Join(e.stub, "cts", "103.json"))
		os.Remove(filepath.Join(e.stub, "ts", "103"))
		mints := readFile(t, filepath.Join(e.stub, "mints.log"))
		s := e.start([]string{"STUB_PUBLIC=1", "STUB_OTHER_HEADSCALE=1"}, "deploy", "music")
		s.expect("Get a single-use key for music")
		s.expect("[y/N]")
		s.send("y")
		s.expect("(hidden):")
		s.sendHidden(e2eViewer)
		s.expect("leads to a different Headscale server than container 100 on pve2")
		s.expect("Tailnet key for music (hidden):")
		if _, err := os.Stat(filepath.Join(e.stub, "cts", "103.json")); err == nil {
			t.Error("the container was created before the key was asked for")
		}
		s.sendHidden(e2ePreauth)
		if c := s.wait(); c != 0 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		mustContain(t, s.output(), "joined the tailnet as music")
		if got := readFile(t, filepath.Join(e.stub, "mints.log")); got != mints {
			t.Error("minted a key the other server would refuse")
		}
		e.afterRun(s)
	})

	t.Run("a host with TAILNET=no is deployed without joining", func(t *testing.T) {
		e.t = t
		ct101 := filepath.Join(e.stub, "cts", "101.json")
		saved := readFile(t, ct101)
		os.Remove(ct101)
		defer writeFile(t, ct101, saved)
		defer os.Remove(filepath.Join(e.stub, "cts", "103.json"))
		os.Remove(filepath.Join(e.stub, "ts", "103"))
		f := filepath.Join(e.repo, "hosts", "music", "container.conf")
		orig := readFile(t, f)
		writeFile(t, f, orig+"TAILNET=no\n")
		defer writeFile(t, f, orig)
		s := e.start([]string{"STUB_PUBLIC=1"}, "deploy", "music")
		s.expect("music stays off the tailnet")
		s.expect("[y/N]")
		s.send("y")
		s.expect("(hidden):")
		s.sendHidden(e2eViewer)
		if c := s.wait(); c != 0 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		mustContain(t, s.output(), "music stays off the tailnet, as set")
		if _, err := os.Stat(filepath.Join(e.stub, "ts", "103")); err == nil {
			t.Error("it joined")
		}
		e.afterRun(s)
		s = e.start(nil, "join", "headscale")
		if c := s.wait(); c != 1 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		mustContain(t, strings.Join(strings.Fields(s.output()), " "), "headscale is set to stay off the tailnet")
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

	t.Run("the CA's key is left to the Certs tab", func(t *testing.T) {
		e.t = t
		key := filepath.Join(e.stub, "vault", "item-5.json")
		saved := readFile(t, key)
		os.Remove(key)
		defer writeFile(t, key, saved)
		s := e.start(nil, "secrets", "audit", "all")
		s.expect("(hidden):")
		s.sendHidden(e2eViewer)
		s.expect("INTERMEDIATE_KEY_B64 is made on the Certs tab")
		if c := s.wait(); c != 1 {
			t.Fatalf("audit: exit %d\n%s", c, s.output())
		}
		e.afterRun(s)
		for _, mode := range [][]string{{"fix", "ca"}, {"update", "ca", "step-ca-keys"}} {
			s := e.start(nil, append([]string{"secrets"}, mode...)...)
			s.expect("(hidden):")
			s.sendHidden(e2eEditor)
			s.expect("INTERMEDIATE_KEY_B64 is skipped.")
			if c := s.wait(); c != 0 {
				t.Fatalf("%v: exit %d\n%s", mode, c, s.output())
			}
			if strings.Contains(s.output(), "INTERMEDIATE_KEY_B64 (hidden)") {
				t.Errorf("%v: asked for it", mode)
			}
			e.afterRun(s)
		}
	})

	t.Run("update music: adds the mount it lacks, restarts, rebuilds", func(t *testing.T) {
		e.t = t
		created := filepath.Join(e.stub, "created", "101.json")
		orig := readFile(t, created)
		// It was also made with the console mode that shows a blank screen.
		writeFile(t, created, strings.NewReplacer(`"--mp0"`, `"--was-mp0"`, `"--cmode","shell"`, `"--cmode","console"`).Replace(orig))
		os.Remove(filepath.Join(e.stub, "ctfs", "101", "rebuilt-from"))
		s := e.start([]string{"STUB_PUBLIC=1"}, "update", "music")
		s.expect("Back up the container")
		s.expect("Add the mount /mnt/nas/navidrome")
		s.expect("Make the Proxmox Console open a shell")
		s.expect("Restart the container")
		s.expect("Update music? [y/N]")
		s.send("y")
		if c := s.wait(); c != 0 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		mustContain(t, s.output(), "music is up to date")
		mustContain(t, readFile(t, created), `"--mp0","/mnt/nas/navidrome,mp=/srv/music,ro=1,shared=1"`)
		mustContain(t, readFile(t, created), `"--cmode","shell"`)
		mustContain(t, readFile(t, filepath.Join(e.stub, "reboots.log")), "101")
		mustContain(t, readFile(t, filepath.Join(e.stub, "vzdump.log")), `["101","--storage","local","--mode","snapshot"`)
		if got := strings.TrimSpace(readFile(t, filepath.Join(e.stub, "freed.log"))); got != `"local:backup/1"` {
			t.Errorf("removed backups: %s", got)
		}
		mustContain(t, readFile(t, filepath.Join(e.stub, "ctfs", "101", "rebuilt-from")), "#music")
		e.afterRun(s)
		// Again: no mount to add, so no restart.
		s = e.start([]string{"STUB_PUBLIC=1"}, "update", "music")
		s.expect("[y/N]")
		s.send("n")
		s.wait()
		if strings.Contains(s.output(), "Restart the container") {
			t.Error("planned a restart with nothing to add")
		}
		if strings.Contains(s.output(), "Proxmox Console") {
			t.Error("planned to set a console mode it has")
		}
		e.afterRun(s)
	})

	t.Run("update stops when the backup fails", func(t *testing.T) {
		e.t = t
		before := readFile(t, filepath.Join(e.stub, "ctexec.log"))
		s := e.start([]string{"STUB_PUBLIC=1", "STUB_BACKUP_FAIL=1"}, "update", "music")
		s.expect("[y/N]")
		s.send("y")
		if c := s.wait(); c != 1 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		mustContain(t, s.output(), "the backup failed", "nothing was changed")
		if strings.Contains(strings.TrimPrefix(readFile(t, filepath.Join(e.stub, "ctexec.log")), before), "nixos-rebuild") {
			t.Error("rebuilt without a backup")
		}
		e.afterRun(s)
	})

	t.Run("deploy ca from a checkout that isn't on GitHub: built here, copied in", func(t *testing.T) {
		e.t = t
		// A build that fails leaves nothing behind.
		s := e.start([]string{"STUB_PUBLIC=0", "STUB_BUILD_FAIL=1"}, "deploy", "ca")
		s.expect("Deploy ca on pve1? [y/N]")
		s.send("y")
		s.expect("(hidden):")
		s.sendHidden(e2eViewer)
		s.expect("building ca on this machine failed. Nothing was created")
		if c := s.wait(); c != 1 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		e.afterRun(s)
		if _, err := os.Stat(filepath.Join(e.stub, "cts", "103.json")); err == nil {
			t.Fatal("a container was created although the build failed")
		}

		os.Remove(filepath.Join(e.stub, "ctfs", "103", "rebuilt-from")) // from an earlier container 103
		s = e.start([]string{"STUB_PUBLIC=0"}, "deploy", "ca")
		s.expect("Build ca's system")
		s.expect("Create the container")
		s.expect("[y/N]")
		s.send("y")
		s.expect("(hidden):")
		s.sendHidden(e2eViewer)
		s.expect("copying 3 of 3 packages into the container")
		s.expect("ca stays off the tailnet, as set")
		s.expect("ca: done, container 103 on pve1")
		if c := s.wait(); c != 0 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		e.afterRun(s)
		b := strings.Split(strings.TrimSpace(readFile(t, filepath.Join(e.stub, "builds.log"))), "\n")
		if last := b[len(b)-1]; !strings.HasPrefix(last, `"path:`) {
			t.Errorf("built from %s, not from the checkout", last)
		}
		if _, err := os.Stat(filepath.Join(e.stub, "ctfs", "103", "rebuilt-from")); err == nil {
			t.Error("nixos-rebuild ran in a container without internet")
		}
	})

	t.Run("dashboard: ports, and a setting saved, committed and pushed", func(t *testing.T) {
		e.t = t
		writeFile(t, filepath.Join(e.repo, "other.txt"), "staged by the user\n")
		run(t, e.repo, "git", "add", "other.txt")
		s := e.startUI([]string{"STUB_ALLOW_BATCH_MASTER=1"})
		s.waitScreen("1 Hosts", "read over SSH", "update waiting")
		s.keys("down", "down", "down", "e") // past ca, headscale and immich
		s.waitScreen("Settings of music", "Listening now", "4533   Navidrome Media Server")
		s.keys("ctrl+u", "tunes", "tab", "4533", "tab", " ", "enter")
		s.waitScreen("Update music now?", "Saved, committed and pushed.")
		s.keys("n")
		s.waitGone("Update music now?")
		s.quitUI()
		e.afterRun(s)
		conf := readFile(t, filepath.Join(e.repo, "hosts", "music", "container.conf"))
		mustContain(t, conf, "\nTAILNET_NAME=tunes\n", "\nWEB_PORT=4533\n")
		if got := strings.TrimSpace(run(t, e.repo, "git", "show", "--name-only", "--format=%s", "HEAD")); got != "music: tailnet name tunes, port 80 leads to 4533\n\nhosts/music/container.conf" {
			t.Errorf("commit: %q", got)
		}
		if got := run(t, e.repo, "git", "status", "--porcelain"); got != "A  other.txt\n" {
			t.Errorf("status: %q", got)
		}
		if a, b := run(t, e.repo, "git", "rev-parse", "HEAD"), run(t, e.repo, "git", "ls-remote", "origin", "main"); !strings.HasPrefix(b, strings.TrimSpace(a)) {
			t.Errorf("not pushed: %s vs %s", a, b)
		}
		run(t, e.repo, "git", "rm", "-q", "-f", "other.txt")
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

	t.Run("status shows attached NAS mounts", func(t *testing.T) {
		e.t = t
		s := e.start(nil, "status")
		if c := s.wait(); c != 0 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		mustContain(t, lineWith(s.output(), "    music "), "101", "pve1", "running", "navidrome attached")
		mustContain(t, lineWith(s.output(), "    immich "), "immich attached")
		e.afterRun(s)
	})

	t.Run("nas --check", func(t *testing.T) {
		e.t = t
		s := e.start(nil, "nas", "--check")
		if c := s.wait(); c != 0 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		out := s.output()
		mustContain(t, out, "NAS 192.0.2.5, NFS options nfsvers=4,hard,noatime",
			"NAS_PATH_OLDAPP in your settings is for an app no host uses",
			"pve3 is offline, so it wasn't checked.",
			"There is no mount unit for /mnt/nas/immich on pve2 yet.")
		row := func(sub string) string { return strings.Join(strings.Fields(lineWith(out, sub)), " ") }
		for sub, want := range map[string]string{
			"    immich       /mnt":  "immich /mnt/tank/data/immich default exported",
			"    navidrome    /mnt":  "navidrome /mnt/tank/media/music custom exported",
			"    immich       pve1 ": "immich pve1 missing yes yes",
			"    immich       pve2 ": "immich pve2 missing no -",
		} {
			if got := row(sub); got != want {
				t.Errorf("row %q, want %q\n%s", got, want, out)
			}
		}
		e.afterRun(s)
	})

	t.Run("nas --check when the NAS doesn't answer showmount", func(t *testing.T) {
		e.t = t
		s := e.start([]string{"STUB_SHOWMOUNT_FAIL=1"}, "nas", "--check")
		if c := s.wait(); c != 0 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		mustContain(t, s.output(), "didn't answer the export list query")
		mustContain(t, strings.Join(strings.Fields(lineWith(s.output(), "    navidrome    /mnt")), " "), "custom unknown")
		mustContain(t, strings.Join(strings.Fields(lineWith(s.output(), "    immich       /mnt")), " "), "default unknown")
		e.afterRun(s)
	})

	t.Run("nas installs units and mounts on every node", func(t *testing.T) {
		e.t = t
		s := e.start(nil, "nas")
		s.expect("Set up the NAS mounts on pve1, pve2? [y/N]")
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
		mustContain(t, s.output(), "immich is mounted on pve2 from 192.0.2.5:/mnt/tank/data/immich.")
		if strings.Contains(s.output(), "Create the .nas marker") {
			t.Error("planned a marker that exists")
		}
		e.afterRun(s)

		// Everything is in place now: nothing to do, and nothing asked.
		s = e.start(nil, "nas")
		if c := s.wait(); c != 0 {
			t.Fatalf("second run: exit %d\n%s", c, s.output())
		}
		mustContain(t, s.output(), "Everything is already in place")
		e.afterRun(s)
	})

	t.Run("nas creates a missing marker through the NFS mount", func(t *testing.T) {
		e.t = t
		marker := filepath.Join(e.stub, "nasfs", "mnt/tank/data/immich", ".nas")
		os.Remove(marker)
		s := e.start(nil, "nas")
		s.expect("Create the .nas marker")
		s.expect("? [y/N]")
		s.send("y")
		if c := s.wait(); c != 0 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		if _, err := os.Stat(marker); err != nil {
			t.Errorf("marker not created on the NAS: %v", err)
		}
		mustContain(t, s.output(), "Created the .nas marker at the root of 192.0.2.5:/mnt/tank/data/immich (through pve1).")
		e.afterRun(s)
	})

	t.Run("nas marker on a read-only share says what to change in TrueNAS", func(t *testing.T) {
		e.t = t
		marker := filepath.Join(e.stub, "nasfs", "mnt/tank/media/music", ".nas")
		os.Remove(marker)
		defer writeFile(t, marker, "")
		s := e.start([]string{"STUB_NAS_RO=/mnt/tank/media/music"}, "nas")
		s.expect("? [y/N]")
		s.send("y")
		if c := s.wait(); c != 1 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		mustContain(t, s.output(), "the NFS share for /mnt/tank/media/music is read-only. In TrueNAS, edit that NFS share and turn off Read Only")
		if _, err := os.Stat(marker); err == nil {
			t.Error("marker exists although the share is read-only")
		}
		for _, n := range []string{"pve1", "pve2"} {
			if fi, err := os.Lstat(filepath.Join(e.stub, "nodes", n, "nas", "navidrome")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
				t.Errorf("%s: navidrome is not the NAS mount any more", n)
			}
		}
		e.afterRun(s)
	})

	t.Run("deploy preflight points at nas for a missing marker", func(t *testing.T) {
		e.t = t
		marker := filepath.Join(e.stub, "nasfs", "mnt/tank/media/music", ".nas")
		os.Remove(marker)
		defer writeFile(t, marker, "")
		os.Remove(filepath.Join(e.stub, "cts", "101.json"))
		defer writeJSONFile(t, filepath.Join(e.stub, "cts", "101.json"), map[string]any{"vmid": 101, "name": "music", "node": "pve1", "status": "running"})
		s := e.start([]string{"STUB_PUBLIC=1"}, "deploy", "music")
		if c := s.wait(); c != 1 {
			t.Fatalf("exit %d\n%s", c, s.output())
		}
		mustContain(t, strings.Join(strings.Fields(s.output()), " "), "marker isn't visible. Let nixlxc create it (the NAS tab, or nixlxc nas)")
		if strings.Contains(s.output(), "touch <dataset>") {
			t.Error("still tells the user to touch the marker by hand")
		}
		e.afterRun(s)
	})

	t.Run("backend under a full-screen UI", func(t *testing.T) { e.t = t; testBackendInProcess(t, e) })
	t.Run("backend reads the cluster through the API", func(t *testing.T) { e.t = t; testBackendAPI(t, e) })

	t.Run("dashboard: settings edited and saved", func(t *testing.T) {
		e.t = t
		cfgPath := filepath.Join(filepath.Dir(e.repo), "config", "nixlxc", "config")
		orig := readFile(t, cfgPath)
		defer os.WriteFile(cfgPath, []byte(orig), 0o600)
		s := e.startUI([]string{"STUB_ALLOW_BATCH_MASTER=1"}, "setup")
		s.waitScreen("4 Settings", "Proxmox entry node", "pve-entry", "NAS_PATH_OLDAPP", "API token secret")
		// Rows: entry node, NAS, base path, NFS options, immich, navidrome,
		// NAS_PATH_OLDAPP, then the API settings.
		s.keys("down", "down", "down", "down", "enter")
		s.keys("/mnt/tank/photos", "enter")
		s.waitScreen("/mnt/tank/photos", "not saved yet")
		s.keys("down", "d") // navidrome: back to the default
		s.waitScreen("default: /mnt/tank/data/navidrome")
		// The API settings: a local address nothing listens on (nothing
		// may leave this machine), and the token, typed hidden. The secret
		// must not reach the screen, an argv or an environment (checked at
		// the end).
		s.keys("down", "down", "enter", "https://127.0.0.1:9", "enter")
		s.keys("down", "enter", e2eAPITokenID, "enter", "down", "enter", e2eAPISecret)
		s.waitScreen("(36 characters)")
		s.keys("enter")
		s.waitScreen("new secret typed (hidden)")
		if strings.Contains(s.screen(), e2eAPISecret) {
			t.Fatal("the API secret is on the screen")
		}
		s.keys("s")
		s.waitScreen("Settings saved")
		s.quitUI()
		cfg := readFile(t, cfgPath)
		mustContain(t, cfg, "NAS_PATH_IMMICH=/mnt/tank/photos\n", "NAS_PATH_OLDAPP=/mnt/tank/old\n",
			"PVE_API_URL=https://127.0.0.1:9\n", "PVE_API_TOKEN_ID="+e2eAPITokenID+"\n", "PVE_API_TOKEN_SECRET="+e2eAPISecret+"\n")
		if strings.Contains(cfg, "NAS_PATH_NAVIDROME") {
			t.Error("navidrome override not reset")
		}
		e.afterRun(s)
	})

	t.Run("dashboard: NAS plan with an ssh login, reviewed and run", func(t *testing.T) {
		e.t = t
		marker := filepath.Join(e.stub, "nasfs", "mnt/tank/data/immich", ".nas")
		os.Remove(marker)
		s := e.startUI([]string{"STUB_ALLOW_BATCH_MASTER=1", "STUB_NEEDS_PASSWORD=pve2", "STUB_PASSWORD_PROMPT=1"})
		s.waitScreen("1 Hosts", "headscale", "music", "read over SSH")
		s.keys("3")
		s.waitScreen("pve2: login needed, press c.", "no marker")
		// The hand-over: ssh gets the real terminal, asks, and gives it back.
		s.keys("c")
		s.waitScreen("ssh needs to ask you something", "authorized_keys")
		s.keys("enter")
		s.expect("root@pve2's password: ")
		s.keys("not-a-real-password", "enter")
		s.waitScreen("Logged in to pve2")
		s.waitGone("login needed", "checking")
		s.waitScreen("immich", "no marker")
		s.keys("a")
		s.waitScreen("Review the plan: Create the NAS marker", "Create the .nas marker", "y accept and run")
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("the marker exists before the plan was accepted")
		}
		s.keys("y")
		s.waitScreen("Finished: Create the NAS marker", "Created the .nas marker")
		if _, err := os.Stat(marker); err != nil {
			t.Errorf("marker not created: %v", err)
		}
		s.keys("enter")
		s.waitScreen("3 NAS ✓")
		s.quitUI()
		e.afterRun(s)
	})

	t.Run("dashboard: secrets checked with a viewer token, then quit cleanly", func(t *testing.T) {
		e.t = t
		s := e.startUI([]string{"STUB_ALLOW_BATCH_MASTER=1"}, "secrets")
		s.waitScreen("2 Secrets", "Not checked yet. Press c", "HEADSCALE_OIDC_ISSUER")
		s.keys("c")
		s.waitScreen("Log in to Proton Pass", "Open the link it prints")
		s.keys("t")
		s.waitScreen("Proton Pass viewer token", "pass-cli pat create")
		s.keys(e2eViewer, "enter")
		s.waitScreen("Logged in to Proton Pass with a viewer token", "Checked 11 fields", "11 present")
		if strings.Contains(s.output(), e2eViewer) {
			t.Fatal("the token reached the terminal")
		}
		// The session exists while the dashboard runs ...
		if sess, _ := filepath.Glob(filepath.Join(e.runBase, "nixlxc.*", "pass-session.*", "session.json")); len(sess) != 1 {
			t.Errorf("pass-cli session files while running: %v", sess)
		}
		s.quitUI()
		// ... and is logged out and wiped on quit, with the SSH masters
		// and the private directory (afterRun).
		argv := strings.Split(strings.TrimSpace(readFile(t, filepath.Join(e.stub, "argv.log"))), "\n")
		lastLogin, lastLogout := -1, -1
		for i, l := range argv {
			if strings.Contains(l, `"prog":"pass-cli"`) && strings.Contains(l, `["login"]`) {
				lastLogin = i
			}
			if strings.Contains(l, `"prog":"pass-cli"`) && strings.Contains(l, `["logout"]`) {
				lastLogout = i
			}
		}
		if lastLogin < 0 || lastLogout < lastLogin {
			t.Errorf("no pass-cli logout after the dashboard's login (login %d, logout %d)", lastLogin, lastLogout)
		}
		e.afterRun(s)
	})

	t.Run("dashboard: browser login, Ctrl-C cancels only the login, then a value is saved", func(t *testing.T) {
		e.t = t
		s := e.startUI([]string{"STUB_ALLOW_BATCH_MASTER=1"}, "secrets")
		s.waitScreen("2 Secrets", "Not checked yet. Press c")
		s.keys("c")
		s.waitScreen("Log in to Proton Pass", "Open the link it prints")
		s.keys("enter")
		s.waitScreen("https://account.example.invalid/desktop/login", "Enter Pass extra password:")
		for !s.echoOff() {
			time.Sleep(10 * time.Millisecond)
		}
		s.master.Write([]byte{3})
		s.waitScreen("Login cancelled")
		s.keys("enter")
		s.waitScreen("Enter Pass extra password:")
		for !s.echoOff() {
			time.Sleep(10 * time.Millisecond)
		}
		s.master.Write([]byte(e2eExtra + "\n"))
		s.waitScreen("Checked 11 fields", "11 present", "logged in as editor")
		s.keys("end", "e")
		s.waitScreen("Set ND_PASSWORDENCRYPTIONKEY")
		s.keys("ctrl+g")
		s.waitScreen("ND_PASSWORDENCRYPTIONKEY is saved in Proton Pass")
		s.quitUI()
		e.afterRun(s)
	})

	// What terminals send for shift with an arrow, and the keys for those that
	// send nothing special.
	t.Run("dashboard: scrolling without Page Up and Page Down", func(t *testing.T) {
		e.t = t
		s := e.startUI([]string{"STUB_ALLOW_BATCH_MASTER=1"})
		s.waitScreen("1 Hosts", "headscale", "read over SSH")
		s.keys("?")
		s.waitScreen("(lines 1 to")
		for _, k := range [][2]string{{"\x1b[1;2B", "\x1b[1;2A"}, {"]", "["}} {
			s.keys(k[0])
			s.waitScreen("(lines 6 to")
			s.keys(k[1])
			s.waitScreen("(lines 1 to")
		}
		s.keys("esc")
		s.quitUI()
		e.afterRun(s)
	})

	t.Run("dashboard: SIGTERM restores the terminal and cleans up", func(t *testing.T) {
		e.t = t
		s := e.startUI([]string{"STUB_ALLOW_BATCH_MASTER=1"})
		s.waitScreen("1 Hosts", "headscale", "read over SSH")
		s.cmd.Process.Signal(syscall.SIGTERM)
		if c := s.wait(); c != 143 {
			t.Errorf("exit %d after SIGTERM", c)
		}
		if s.scr.altOn {
			t.Error("the terminal was left on the alternate screen")
		}
		mustContain(t, s.screen(), "nixlxc stopped because it received a request to terminate")
		e.afterRun(s)
	})

	t.Run("no terminal: the argument-less forms say what to pass", func(t *testing.T) {
		e.t = t
		for _, args := range [][]string{{"deploy"}, {"rotate"}, {"join"}, {"secrets"}} {
			c := exec.Command(e.bin, args...)
			c.Dir, c.Env = e.repo, e.env
			out, err := c.CombinedOutput()
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() != 2 || !strings.Contains(string(out), "usage: nixlxc "+args[0]+" ") {
				t.Errorf("%v without a terminal: %v\n%s", args, err, out)
			}
		}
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

	t.Run("dashboard: starts on the hosts of the stub cluster", func(t *testing.T) {
		e.t = t
		s := e.startUI([]string{"STUB_ALLOW_BATCH_MASTER=1"})
		s.waitScreen("1 Hosts", "2 Secrets", "3 NAS", "4 Settings", "Nodes ✓ pve1 (entry)", "pve3 offline", "read over SSH", "· off")
		scr := s.screen()
		row := func(h string) string { return strings.Join(strings.Fields(lineWith(scr, " "+h+" ")), " ") }
		for h, want := range map[string]string{
			"ca":        "ca ✓ running 103 pve1 · off · none",
			"headscale": "headscale ✓ running 100 pve2",
			"music":     "music ✓ running 101 pve1",
			"immich":    "immich ✓ running 102 pve1",
		} {
			if got := row(h); !strings.Contains(got, want) {
				t.Errorf("hosts row %q, want it to contain %q\n%s", got, want, scr)
			}
		}
		if p := os.Getenv("NIXLXC_E2E_TRANSCRIPT"); p != "" {
			os.WriteFile(p, []byte(scr), 0o600)
		}
		s.quitUI()
		e.afterRun(s)
	})

	e.t = t
	e.checkLeaks()
}

// checkLeaks: no secret (extra ones included) may appear in a logged argv, in
// a program's environment or in any terminal output.
func (e *env) checkLeaks(extra ...string) {
	t := e.t
	t.Helper()
	argv := readFile(t, filepath.Join(e.stub, "argv.log"))
	transcript := strings.Join(e.outputs, "\n")
	vault, _ := filepath.Glob(filepath.Join(e.stub, "vault", "*.json"))
	leak := append(append([]string{}, secretsForLeakCheck...), extra...)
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

// --- the dashboard on the pty -------------------------------------------------------

// screen: what the dashboard shows right now.
func (s *session) screen() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.scr.text()
}

// waitScreen waits until the screen shows every one of subs at once.
func (s *session) waitScreen(subs ...string) {
	s.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		scr := s.screen()
		all := true
		for _, sub := range subs {
			all = all && strings.Contains(scr, sub)
		}
		if all {
			return
		}
		select {
		case <-s.done:
			s.t.Fatalf("the dashboard exited (%d) before showing %q. Screen:\n%s", s.code, subs, s.screen())
		default:
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("timeout waiting for %q on the screen:\n%s", subs, scr)
		}
		time.Sleep(30 * time.Millisecond)
	}
}

// keys types keys into the dashboard, one at a time: "enter", "esc", "up",
// "down", "tab", or literal text.
func (s *session) keys(keys ...string) {
	s.t.Helper()
	named := map[string]string{"enter": "\r", "esc": "\x1b", "up": "\x1b[A", "down": "\x1b[B", "tab": "\t", "ctrl+u": "\x15", "ctrl+c": "\x03", "ctrl+g": "\x07", "end": "\x1b[F", "backspace": "\x7f"}
	for _, k := range keys {
		b, ok := named[k]
		if !ok {
			b = k
		}
		if _, err := s.master.Write([]byte(b)); err != nil {
			s.t.Fatal(err)
		}
		// A lone escape is told from the start of a sequence by a pause.
		if k == "esc" {
			time.Sleep(300 * time.Millisecond)
		} else {
			time.Sleep(120 * time.Millisecond)
		}
	}
}

// quitUI presses q and expects a clean exit with the terminal given back.
func (s *session) quitUI() {
	s.t.Helper()
	s.keys("q")
	if c := s.wait(); c != 0 {
		s.t.Fatalf("exit %d after q. Screen:\n%s", c, s.screen())
	}
	s.mu.Lock()
	alt := s.scr.altOn
	s.mu.Unlock()
	if alt {
		s.t.Error("the terminal was left on the alternate screen")
	}
	if strings.Contains(s.output(), "==> ") {
		s.t.Errorf("line-mode output reached the dashboard's terminal:\n%q", s.output())
	}
}

// waitGone waits until the screen shows none of subs.
func (s *session) waitGone(subs ...string) {
	s.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		scr := s.screen()
		any := false
		for _, sub := range subs {
			any = any || strings.Contains(scr, sub)
		}
		if !any {
			return
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("timeout waiting for %q to go from the screen:\n%s", subs, scr)
		}
		time.Sleep(30 * time.Millisecond)
	}
}
