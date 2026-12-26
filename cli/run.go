package main

// Process-wide runtime: the private temp directory, cleanup on every exit
// path (normal return, error, Ctrl-C, SIGTERM, SIGHUP, panic), and the one
// place child processes are started.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/KleinDev0/NixOS/cli/state"
)

type cleanupFunc struct {
	id int
	fn func()
}

var rt struct {
	mu        sync.Mutex
	dir       string   // private 0700 dir on tmpfs, created on first use
	lock      *os.File // held in dir until the process ends, see leftovers.go
	cleanups  []cleanupFunc
	nextID    int
	early     sync.WaitGroup // cleanups running before the exit
	exiting   bool
	termFd    int
	termState *term.State
}

// tmpfsMagic and ramfsMagic: statfs f_type of RAM-backed filesystems.
const (
	tmpfsMagic = 0x01021994
	ramfsMagic = 0x858458f6
)

// ramBacked reports whether dir is a writable directory on tmpfs/ramfs, so
// secrets written below it never reach a disk.
func ramBacked(dir string) bool {
	if dir == "" || !filepath.IsAbs(dir) {
		return false
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return false
	}
	if st.Type != tmpfsMagic && st.Type != ramfsMagic {
		return false
	}
	return syscall.Access(dir, 0x2|0x1) == nil // W_OK|X_OK
}

// shmDir: where private directories go without a usable $XDG_RUNTIME_DIR. A
// variable so that tests never see the real one.
var shmDir = "/dev/shm"

// runtimeBases: the RAM-backed directories private directories may be in,
// best first.
func runtimeBases() []string {
	var out []string
	for _, d := range []string{os.Getenv("XDG_RUNTIME_DIR"), shmDir} {
		if ramBacked(d) && !contains(out, d) {
			out = append(out, d)
		}
	}
	return out
}

func isExiting() bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.exiting
}

// privateDir returns the run's private directory (0700) on a RAM-backed
// filesystem: $XDG_RUNTIME_DIR if it is one, else /dev/shm. Everything secret
// that touches a file lives below it, and it is removed on every exit path.
func privateDir() (string, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.dir != "" {
		return rt.dir, nil
	}
	if rt.exiting {
		return "", errCancelled // nothing would remove it any more
	}
	bases := runtimeBases()
	if len(bases) == 0 {
		return "", errors.New("no RAM-backed directory for secrets: neither $XDG_RUNTIME_DIR nor /dev/shm is a writable tmpfs")
	}
	old := syscall.Umask(0o077)
	d, err := os.MkdirTemp(bases[0], privatePrefix)
	syscall.Umask(old)
	if err != nil {
		return "", fmt.Errorf("creating a private temp dir: %w", err)
	}
	if err := os.Chmod(d, 0o700); err != nil {
		os.RemoveAll(d)
		return "", err
	}
	if rt.lock, err = lockPrivateDir(d); err != nil {
		os.RemoveAll(d)
		return "", fmt.Errorf("locking the private temp dir: %w", err)
	}
	rt.dir = d
	return d, nil
}

// privateSubdir creates a fresh 0700 directory inside the private dir.
func privateSubdir(prefix string) (string, error) {
	d, err := privateDir()
	if err != nil {
		return "", err
	}
	s, err := os.MkdirTemp(d, prefix)
	if err != nil {
		return "", err
	}
	return s, os.Chmod(s, 0o700)
}

// addCleanup registers fn to run at exit (last registered runs first) and
// returns a function that runs it now and unregisters it.
func addCleanup(fn func()) (runNow func()) {
	rt.mu.Lock()
	if rt.exiting {
		rt.mu.Unlock()
		select {} // too late to clean up after anything new
	}
	rt.nextID++
	id := rt.nextID
	rt.cleanups = append(rt.cleanups, cleanupFunc{id, fn})
	rt.mu.Unlock()
	var once sync.Once
	return func() {
		rt.mu.Lock()
		found := false
		for i, c := range rt.cleanups {
			if c.id == id {
				rt.cleanups = append(rt.cleanups[:i], rt.cleanups[i+1:]...)
				found = true
				rt.early.Add(1)
				break
			}
		}
		rt.mu.Unlock()
		if found {
			defer rt.early.Done()
			once.Do(fn)
		}
	}
}

var cleanupOnce sync.Once

// runCleanups runs every registered cleanup, restores the terminal and
// removes the private dir. Safe to call more than once and from any goroutine.
func runCleanups() {
	cleanupOnce.Do(func() {
		rt.mu.Lock()
		rt.exiting = true
		list := append([]cleanupFunc(nil), rt.cleanups...)
		rt.cleanups = nil
		dir := rt.dir
		rt.mu.Unlock()
		sort.SliceStable(list, func(i, j int) bool { return list[i].id > list[j].id })
		for _, c := range list {
			func() {
				defer func() { _ = recover() }()
				c.fn()
			}()
		}
		rt.early.Wait() // a logout the user asked for just before quitting
		var rmErr error
		if dir != "" {
			rmErr = removePrivateDir(dir)
		}
		if rt.termState != nil {
			_ = term.Restore(rt.termFd, rt.termState)
		}
		if rmErr != nil {
			fmt.Fprintf(os.Stderr, "nixlxc could not remove its temporary files (%v). Delete %s yourself.\n", rmErr, dir)
		}
		if logoutFailed.Load() {
			fmt.Fprintln(os.Stderr, logoutFailedNote)
		}
	})
}

// setupRuntime saves the terminal state (restored on exit, so an interrupted
// hidden prompt never leaves echo off) and installs the signal handlers.
//
// While the dashboard holds the terminal (raw mode, alternate screen, mouse
// and keyboard modes), nothing may be written to it and the saved state is
// not enough to give it back: the handler first asks the dashboard to stop,
// which restores the terminal completely, and only then cleans up, says what
// happened and exits.
func setupRuntime() {
	syscall.Umask(0o077)
	fd := int(os.Stdin.Fd())
	if term.IsTerminal(fd) {
		if st, err := term.GetState(fd); err == nil {
			rt.termFd, rt.termState = fd, st
		}
	}
	// A closed output (nixlxc status | head) is a failed write, not the end
	// of the process: its cleanups still have to run.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		sig := <-ch
		for sig == syscall.SIGINT && terminalLent.Load() {
			sig = <-ch
		}
		sigCaught.Store(true)
		code, name := 130, "an interrupt (Ctrl-C)"
		switch sig {
		case syscall.SIGTERM:
			code, name = 143, "a request to terminate (SIGTERM)"
		case syscall.SIGHUP:
			code, name = 129, "a hangup (SIGHUP): its terminal went away"
		}
		uiHook.mu.Lock()
		stop, done := uiHook.stop, uiHook.done
		uiHook.mu.Unlock()
		if stop != nil {
			stop()
			select {
			case <-done:
			case <-time.After(15 * time.Second):
			}
			fmt.Fprintf(os.Stderr, "nixlxc stopped because it received %s. It is closing its connections and removing its temporary files.\n", name)
		} else {
			fmt.Fprintf(os.Stderr, "\n==> interrupted (%v), cleaning up\n", sig)
		}
		runCleanups()
		os.Exit(code)
	}()
}

// terminalLent: pass-cli's login has the terminal. Ctrl-C reaches the whole
// foreground group; it is meant for the login, so nixlxc ignores it.
var terminalLent atomic.Bool

// sigCaught: a signal is being handled; the handler exits the process.
var sigCaught atomic.Bool

func signalled() bool { return sigCaught.Load() }

// uiHook: how the signal handler stops a running dashboard (stop) and learns
// that it has given the terminal back (done is closed).
var uiHook struct {
	mu   sync.Mutex
	stop func()
	done chan struct{}
}

func setUIHook(stop func(), done chan struct{}) {
	uiHook.mu.Lock()
	uiHook.stop, uiHook.done = stop, done
	uiHook.mu.Unlock()
}

// cmdOpts: how to run a child. Nil writers mean: stdout discarded, stderr to
// the current output (the terminal in line mode, the running plan's Output
// under a full-screen UI, nowhere otherwise). env nil means the scrubbed
// parent environment. ctx nil means the running operation's context, if any.
type cmdOpts struct {
	ctx    context.Context
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
	env    []string
	dir    string
	atExit bool // a cleanup step: runs even while the process is exiting
}

// scrubbedEnv: the parent environment without any Proton Pass credentials or
// session settings, which are only ever given to pass-cli explicitly.
func scrubbedEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "PROTON_PASS_") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// runCmd runs a program (never through a shell). Values passed in args are
// visible to every local user via ps, so callers never put secrets there.
func runCmd(name string, args []string, o cmdOpts) error {
	if !o.atExit && isExiting() {
		select {} // the signal handler is about to exit the process
	}
	ctx := o.ctx
	if ctx == nil && !o.atExit {
		ctx = opCtx()
	}
	var c *exec.Cmd
	if ctx != nil {
		if ctx.Err() != nil {
			return state.ErrCancelled
		}
		c = exec.CommandContext(ctx, name, args...)
	} else {
		c = exec.Command(name, args...)
	}
	c.Stdin = o.stdin
	// A nil writer gives the child /dev/null itself, not a pipe: a child
	// that daemonizes (ssh -f for the control master) must not hold a pipe
	// that Wait would then wait on.
	if o.stdout != io.Discard {
		c.Stdout = o.stdout
	}
	stderr := o.stderr
	if stderr == nil {
		stderr = rawOut()
	}
	if stderr != io.Discard {
		c.Stderr = stderr
	}
	// Under a full-screen UI, children get no controlling terminal: nothing
	// can open /dev/tty to prompt or draw over the screen. Nor do cleanup
	// steps: a second Ctrl-C must not cut a logout short.
	if uiOwnsTerminal() || o.atExit {
		c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if ctx != nil {
			// Cancelling stops the child's whole process group (it leads
			// its own session), not just the child: ssh's ProxyCommand and
			// anything it started would otherwise keep running, and keep
			// writing to the running plan's output, until WaitDelay.
			c.Cancel = func() error {
				if err := syscall.Kill(-c.Process.Pid, syscall.SIGTERM); err != nil {
					return c.Process.Kill()
				}
				return nil
			}
		}
	}
	c.Env = o.env
	if c.Env == nil {
		c.Env = scrubbedEnv()
	}
	c.Dir = o.dir
	c.WaitDelay = 5 * time.Second
	err := c.Run()
	if ctx != nil && ctx.Err() != nil {
		return state.ErrCancelled
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		return nil
	}
	return err
}

// requireCmds fails unless every program is on PATH.
func requireCmds(names ...string) error {
	for _, n := range names {
		if _, err := exec.LookPath(n); err != nil {
			return fmt.Errorf("required command not found: %s (run nixlxc inside `nix develop` at the repo root)", n)
		}
	}
	return nil
}

// exitCode lets a command end with a specific status without "ERROR:".
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

// errCancelled: the user said no or backed out. Not an error.
var errCancelled = state.ErrCancelled

// drainCleanups runs every registered cleanup now without marking the process
// as exiting. Tests that drive the backend in-process use it.
func drainCleanups() {
	rt.mu.Lock()
	list := append([]cleanupFunc(nil), rt.cleanups...)
	rt.cleanups = nil
	rt.mu.Unlock()
	sort.SliceStable(list, func(i, j int) bool { return list[i].id > list[j].id })
	for _, c := range list {
		c.fn()
	}
}
