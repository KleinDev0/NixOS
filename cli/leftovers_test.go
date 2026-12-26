package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/KleinDev0/NixOS/cli/state"
)

// fakePass is a pass-cli that keeps a login in session.json, as the real one
// does, and logs every logout with its session directory. body runs first.
func fakePass(t *testing.T, body string) (logouts func() string) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "log")
	fakeCommand(t, "pass-cli", `s=$PROTON_PASS_SESSION_DIR
[ "$1" != logout ] || echo "$s" >>'`+log+`'
`+body+`
case $1 in
login) touch "$s/session.json" ;;
logout) rm -f "$s/session.json" ;;
esac
`)
	logoutFailed.Store(false)
	t.Cleanup(func() { logoutFailed.Store(false) })
	return func() string {
		b, _ := os.ReadFile(log)
		return string(b)
	}
}

// leftover makes the private directory of an earlier run with a login in it.
// The lock is still held; close it to end that run.
func leftover(t *testing.T) (dir string, lock *os.File) {
	t.Helper()
	dir, err := os.MkdirTemp(shmDir, privatePrefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if lock, err = lockPrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
	writeFile(t, filepath.Join(dir, sessionPrefix+"1", "session.json"), "{}")
	writeFile(t, filepath.Join(dir, "render.1", "music", "a.env"), "A=b\n")
	return dir, lock
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// sweep runs the cleaning to its end.
func sweep(t *testing.T) {
	t.Helper()
	never := make(chan struct{})
	for _, base := range runtimeBases() {
		ents, _ := os.ReadDir(base)
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), privatePrefix) {
				cleanLeftover(filepath.Join(base, e.Name()), never)
			}
		}
	}
}

func TestTestsStayAwayFromRealDirs(t *testing.T) {
	for _, d := range append(runtimeBases(), shmDir) {
		if !strings.HasPrefix(d, "/dev/shm/test-nixlxc.") {
			t.Errorf("a test would look in %s", d)
		}
	}
}

func TestLeftovers(t *testing.T) {
	logouts := fakePass(t, "")
	own, err := privateDir()
	if err != nil {
		t.Fatal(err)
	}
	dead, lock := leftover(t)
	lock.Close()
	live, _ := leftover(t)
	sweep(t)
	if exists(dead) {
		t.Error("the directory of a dead run is still there")
	}
	if got, want := logouts(), filepath.Join(dead, sessionPrefix+"1")+"\n"; got != want {
		t.Errorf("logged out %q, want %q", got, want)
	}
	if !exists(filepath.Join(live, sessionPrefix+"1", "session.json")) || !exists(filepath.Join(live, "render.1", "music", "a.env")) {
		t.Error("a live run's directory was touched")
	}
	if !exists(own) {
		t.Error("this run's own directory was removed")
	}
	if logoutFailed.Load() {
		t.Error("a logout is said to have failed")
	}
}

func TestLeftoversOfOtherKinds(t *testing.T) {
	logouts := fakePass(t, "")
	old := time.Now().Add(-48 * time.Hour)
	mk := func(name string, mode os.FileMode, age time.Time, files ...string) string {
		d := filepath.Join(shmDir, privatePrefix+name)
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(d) })
		for _, f := range files {
			writeFile(t, filepath.Join(d, f), "")
		}
		os.Chmod(d, mode)
		os.Chtimes(d, age, age)
		return d
	}
	session := sessionPrefix + "1/session.json"
	// Without a lock file: an older version's, which may be running.
	keep := map[string]string{
		"no lock":        mk("nolock", 0o700, old, session),
		"empty, but new": mk("new", 0o700, time.Now()),
		"open to others": mk("mode", 0o755, old, lockName, session),
	}
	gone := mk("old", 0o700, old)
	// A symlink to a directory that would be cleaned, and a symlink as lock.
	target := filepath.Join(shmDir, "elsewhere")
	writeFile(t, filepath.Join(target, session), "")
	writeFile(t, filepath.Join(target, lockName), "")
	t.Cleanup(func() { os.RemoveAll(target) })
	link := filepath.Join(shmDir, privatePrefix+"link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(link) })
	keep["a symlink"], keep["its target"] = link, filepath.Join(target, session)
	ll := mk("locklink", 0o700, time.Now(), session)
	os.Symlink(filepath.Join(target, lockName), filepath.Join(ll, lockName))
	keep["a symlink as lock"] = ll
	file := filepath.Join(shmDir, privatePrefix+"file")
	writeFile(t, file, "")
	t.Cleanup(func() { os.Remove(file) })
	keep["a file"] = file

	sweep(t)
	for what, p := range keep {
		if !exists(p) {
			t.Errorf("%s: removed", what)
		}
	}
	if exists(gone) {
		t.Error("an old empty directory is still there")
	}
	if l := logouts(); l != "" {
		t.Errorf("logged out %q", l)
	}
}

// Only root can make another user's directory, so this one is "foreign" by
// being owned by someone else already.
func TestForeignDirIsIgnored(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("everything here is root's")
	}
	fi, err := os.Lstat("/proc/1")
	if err != nil || int(fi.Sys().(*syscall.Stat_t).Uid) == os.Geteuid() {
		t.Skip("no directory of another user at hand")
	}
	logouts := fakePass(t, "")
	cleanLeftover("/proc/1", make(chan struct{}))
	if l := logouts(); l != "" {
		t.Errorf("logged out %q", l)
	}
}

// Quitting stops the cleaning, waits for the logout under way and leaves the
// rest to the next run.
func TestQuitWhileCleaningLeftovers(t *testing.T) {
	logouts := fakePass(t, `[ "$1" != logout ] || sleep 1`)
	var dirs []string
	for i := 0; i < 3; i++ {
		d, lock := leftover(t)
		lock.Close()
		dirs = append(dirs, d)
	}
	cleanLeftovers()
	for i := 0; logouts() == "" && i < 200; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	drainCleanups()
	left := 0
	for _, d := range dirs {
		if exists(d) {
			left++
			if !exists(filepath.Join(d, sessionPrefix+"1", "session.json")) {
				t.Errorf("%s is half cleaned", d)
			}
		}
	}
	if n := strings.Count(logouts(), "\n"); n != 1 || left != 2 {
		t.Errorf("%d logouts and %d directories left, want 1 and 2", n, left)
	}
}

func TestLogoutFailsOrHangs(t *testing.T) {
	old := logoutLimit
	logoutLimit = 300 * time.Millisecond
	t.Cleanup(func() { logoutLimit = old })
	for name, body := range map[string]string{
		"fails": `[ "$1" != logout ] || exit 1`,
		"hangs": `[ "$1" != logout ] || sleep 60`,
	} {
		t.Run(name, func(t *testing.T) {
			fakePass(t, body)
			p, err := passLoginToken(context.Background(), "viewer", []byte("pst_x"))
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			p.Close()
			if d := time.Since(start); d > 4*time.Second {
				t.Errorf("it took %v", d)
			}
			if exists(p.dir) || exists(p.work) {
				t.Error("the local files are still there")
			}
			if !logoutFailed.Load() {
				t.Error("the user is not told")
			}
			// The same for a leftover.
			logoutFailed.Store(false)
			d, lock := leftover(t)
			lock.Close()
			sweep(t)
			if exists(d) || !logoutFailed.Load() {
				t.Errorf("leftover: still there %v, told %v", exists(d), logoutFailed.Load())
			}
		})
	}
}

// Nothing was logged in, so there is nothing to warn about.
func TestFailedLoginThenFailedLogout(t *testing.T) {
	fakePass(t, "exit 1")
	if _, err := passLoginToken(context.Background(), "viewer", []byte("pst_x")); err == nil {
		t.Fatal("logged in")
	}
	if logoutFailed.Load() {
		t.Error("a session is said to be left at Proton")
	}
}

func TestReplacedLoginIsLoggedOut(t *testing.T) {
	logouts := fakePass(t, "")
	b := newBackend(nil).(*backend)
	b.Attach(&recFrontend{})
	t.Cleanup(func() { setUIOwnsTerminal(false) })
	ctx := context.Background()
	if err := b.Login(ctx, state.Viewer, "pst_x"); err != nil {
		t.Fatal(err)
	}
	first := b.pass
	if err := b.LoginWeb(ctx); err != nil {
		t.Fatal(err)
	}
	if exists(first.dir) || logouts() != first.dir+"\n" {
		t.Errorf("the replaced login: directory there %v, logouts %q", exists(first.dir), logouts())
	}
	if !exists(filepath.Join(b.pass.dir, "session.json")) {
		t.Error("the new login is gone")
	}
}

// panicLoggedIn is a run of nixlxc that crashes while it is logged in.
func panicLoggedIn() int {
	shmDir = os.Getenv("XDG_RUNTIME_DIR")
	return realMain(func() error {
		if _, err := passLoginToken(context.Background(), "viewer", []byte("pst_x")); err != nil {
			return err
		}
		panic("boom")
	})
}

func TestPanicLogsOut(t *testing.T) {
	logouts := fakePass(t, "")
	base, err := os.MkdirTemp(shmDir, "panic.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	c := exec.Command(os.Args[0])
	c.Env = append(os.Environ(), "NIXLXC_TEST_PANIC=1", "XDG_RUNTIME_DIR="+base)
	out, err := c.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "boom") {
		t.Fatalf("it did not crash: %v\n%s", err, out)
	}
	if !strings.HasPrefix(logouts(), base) {
		t.Errorf("logged out %q", logouts())
	}
	if ents, _ := os.ReadDir(base); len(ents) > 0 {
		t.Errorf("left behind: %v", ents)
	}
}

// Closing a session stops the pass-cli that is running and waits for it, so
// that it can't store a login in a directory that is gone.
func TestCloseStopsPassCLI(t *testing.T) {
	t.Run("command", func(t *testing.T) {
		started := filepath.Join(t.TempDir(), "started")
		fakePass(t, `[ "$1" != inject ] || { touch '`+started+`'; sleep 60; }`)
		p, err := passLoginToken(context.Background(), "viewer", []byte("pst_x"))
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- p.cmd([]string{"inject"}, cmdOpts{}) }()
		waitFor(t, started)
		p.Close()
		select {
		case err := <-done:
			if !errors.Is(err, errCancelled) {
				t.Errorf("got %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("the command goes on")
		}
		if err := p.cmd([]string{"info"}, cmdOpts{}); !errors.Is(err, errCancelled) {
			t.Errorf("a closed session still works: %v", err)
		}
	})
	// The UI gives up on the terminal at once and leaves pass-cli running.
	t.Run("browser login", func(t *testing.T) {
		started := filepath.Join(t.TempDir(), "started")
		logouts := fakePass(t, `[ "$1" != login ] || { touch '`+started+`'; exec sleep 60; }`)
		ended := make(chan error, 1)
		_, err := passLoginWeb(func(c *exec.Cmd) error {
			go func() { ended <- c.Run() }()
			waitFor(t, started)
			return state.ErrCancelled
		})
		if !errors.Is(err, errCancelled) {
			t.Errorf("got %v", err)
		}
		select {
		case <-ended:
		case <-time.After(time.Second):
			t.Error("pass-cli login goes on")
		}
		dir := strings.TrimSpace(logouts())
		if dir == "" || exists(dir) {
			t.Errorf("session directory %q: not logged out or not removed", dir)
		}
	})
}

func waitFor(t *testing.T, path string) {
	t.Helper()
	for i := 0; !exists(path); i++ {
		if i > 500 {
			t.Fatalf("%s never appeared", filepath.Base(path))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPassCLILogin(t *testing.T) {
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	if passCLILogin() {
		t.Error("a login where there is none")
	}
	// Unreadable: only its existence counts.
	f := filepath.Join(data, "proton-pass-cli", ".session", "session.json")
	writeFile(t, f, "")
	os.Chmod(f, 0)
	if !passCLILogin() {
		t.Error("the login was not seen")
	}
	t.Setenv("PROTON_PASS_SESSION_DIR", t.TempDir())
	if passCLILogin() {
		t.Error("looked in the default directory although another is set")
	}
}

// --- the real process, against the stubs ------------------------------------------

func (e *env) sessions() []string {
	s, _ := filepath.Glob(filepath.Join(e.runBase, privatePrefix+"*", sessionPrefix+"*", "session.json"))
	return s
}

// loggedOut: pass-cli logout ran for the session directory of that file.
func (e *env) loggedOut(sess string) bool {
	for _, l := range strings.Split(readFile(e.t, filepath.Join(e.stub, "env.log")), "\n") {
		if strings.Contains(l, `"argv":["logout"]`) && strings.Contains(l, `"PROTON_PASS_SESSION_DIR=`+filepath.Dir(sess)+`"`) {
			return true
		}
	}
	return false
}

// uiLogin opens the dashboard and logs in with a token.
func (e *env) uiLogin(extraEnv ...string) *session {
	e.t.Helper()
	s := e.startUI(append([]string{"STUB_ALLOW_BATCH_MASTER=1"}, extraEnv...), "secrets")
	s.waitScreen("Proton Pass: not logged in", "Not checked yet")
	s.keys("c")
	s.waitScreen("Log in to Proton Pass", "until you close nixlxc")
	s.keys("t")
	s.waitScreen("Paste it here")
	s.master.Write([]byte("\x1b[200~" + e2eViewer + "\x1b[201~"))
	time.Sleep(200 * time.Millisecond)
	s.keys("enter")
	return s
}

func TestE2EPassSession(t *testing.T) {
	e := setupEnv(t)
	only := func(t *testing.T) string {
		t.Helper()
		if s := e.sessions(); len(s) == 1 {
			return s[0]
		}
		t.Fatalf("sessions: %v", e.sessions())
		return ""
	}

	t.Run("killed runs are cleaned up, live ones are not touched", func(t *testing.T) {
		e.t = t
		dead := e.uiLogin()
		dead.waitScreen("Proton Pass: logged in as viewer", "Checked")
		deadSess := only(t)
		dead.cmd.Process.Kill()
		dead.wait()
		if !exists(deadSess) {
			t.Fatal("the killed run left nothing behind, so this tests nothing")
		}
		live := e.uiLogin()
		live.waitScreen("Proton Pass: logged in as viewer", "Checked")
		for i := 0; exists(deadSess) && i < 200; i++ {
			time.Sleep(20 * time.Millisecond)
		}
		liveSess := only(t)
		if !e.loggedOut(deadSess) {
			t.Error("the killed run's session was not logged out")
		}
		// A third run, while the second is logged in.
		if c := e.start([]string{"STUB_ALLOW_BATCH_MASTER=1"}, "status").wait(); c != 0 {
			t.Errorf("status: exit %d", c)
		}
		if only(t) != liveSess || e.loggedOut(liveSess) {
			t.Error("a live run's session was touched")
		}
		live.keys("c")
		live.waitScreen("Proton Pass: logged in as viewer", "Checked")
		live.quitUI()
		if !e.loggedOut(liveSess) {
			t.Error("not logged out at the end")
		}
		// The killed run's ssh masters are not this test's concern.
		os.RemoveAll(filepath.Join(e.stub, "masters"))
		e.afterRun(live)
	})

	t.Run("a failed logout is said after the dashboard has closed", func(t *testing.T) {
		e.t = t
		s := e.uiLogin("STUB_LOGOUT_FAILS=1")
		s.waitScreen("Proton Pass: logged in as viewer", "Checked")
		s.quitUI()
		mustContain(t, s.screen(), "Proton may still list the session", "Session management")
		e.afterRun(s)
	})

	t.Run("quitting waits for a logout under way", func(t *testing.T) {
		e.t = t
		s := e.uiLogin("STUB_PASS_SLOW=logout")
		s.waitScreen("Proton Pass: logged in as viewer", "Checked")
		os.Remove(filepath.Join(e.stub, "slow"))
		start := time.Now()
		s.keys("l")
		waitFor(t, filepath.Join(e.stub, "slow"))
		s.quitUI()
		if d := time.Since(start); d < 5*time.Second {
			t.Errorf("it ended after %v, in the middle of the logout", d)
		}
		if strings.Contains(s.output(), "may still list") {
			t.Error("the logout did not succeed")
		}
		e.afterRun(s)
	})

	for name, sig := range map[string]syscall.Signal{"SIGTERM": syscall.SIGTERM, "SIGHUP": syscall.SIGHUP, "quit": 0} {
		for _, slow := range []string{"login", "inject"} {
			t.Run(name+" during pass-cli "+slow, func(t *testing.T) {
				e.t = t
				os.Remove(filepath.Join(e.stub, "slow"))
				s := e.uiLogin("STUB_PASS_SLOW=" + slow)
				waitFor(t, filepath.Join(e.stub, "slow"))
				if sig != 0 {
					s.cmd.Process.Signal(sig)
				} else {
					s.keys("esc", "q")
				}
				if c, want := s.wait(), map[syscall.Signal]int{syscall.SIGTERM: 143, syscall.SIGHUP: 129}[sig]; c != want {
					t.Errorf("exit %d, want %d\n%s", c, want, s.screen())
				}
				// Longer than the stub would have taken to log in.
				time.Sleep(5500 * time.Millisecond)
				e.afterRun(s)
			})
		}
	}

	t.Run("SIGTERM during the browser login", func(t *testing.T) {
		e.t = t
		s := e.startUI([]string{"STUB_ALLOW_BATCH_MASTER=1"}, "secrets")
		s.waitScreen("Not checked yet")
		s.keys("c")
		s.waitScreen("Log in to Proton Pass")
		s.keys("enter")
		s.waitScreen("Enter Pass extra password:")
		start := time.Now()
		s.cmd.Process.Signal(syscall.SIGTERM)
		if c := s.wait(); c != 143 {
			t.Errorf("exit %d", c)
		}
		if d := time.Since(start); d > 8*time.Second {
			t.Errorf("it took %v", d)
		}
		if strings.Contains(s.output(), "may still list") {
			t.Error("warns about a session that never was")
		}
		e.afterRun(s)
	})
}
