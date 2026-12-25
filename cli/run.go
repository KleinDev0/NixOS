package main

// Process-wide runtime: the private temp directory, cleanup on every exit
// path (normal return, error, Ctrl-C, SIGTERM, SIGHUP, panic), and the one
// place child processes are started.

import (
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
	"syscall"
	"time"

	"golang.org/x/term"
)

type cleanupFunc struct {
	id int
	fn func()
}

var rt struct {
	mu        sync.Mutex
	dir       string // private 0700 dir on tmpfs, created on first use
	cleanups  []cleanupFunc
	nextID    int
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

// privateDir returns the run's private directory (0700) on a RAM-backed
// filesystem: $XDG_RUNTIME_DIR if it is one, else /dev/shm. Everything secret
// that touches a file lives below it, and it is removed on every exit path.
func privateDir() (string, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.dir != "" {
		return rt.dir, nil
	}
	base := os.Getenv("XDG_RUNTIME_DIR")
	if !ramBacked(base) {
		base = "/dev/shm"
	}
	if !ramBacked(base) {
		return "", errors.New("no RAM-backed directory for secrets: neither $XDG_RUNTIME_DIR nor /dev/shm is a writable tmpfs")
	}
	old := syscall.Umask(0o077)
	d, err := os.MkdirTemp(base, "nixlxc.")
	syscall.Umask(old)
	if err != nil {
		return "", fmt.Errorf("creating a private temp dir: %w", err)
	}
	if err := os.Chmod(d, 0o700); err != nil {
		os.RemoveAll(d)
		return "", err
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
				break
			}
		}
		rt.mu.Unlock()
		if found {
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
		if dir != "" {
			os.RemoveAll(dir)
		}
		if rt.termState != nil {
			_ = term.Restore(rt.termFd, rt.termState)
		}
	})
}

// setupRuntime saves the terminal state (restored on exit, so an interrupted
// hidden prompt never leaves echo off) and installs the signal handlers.
func setupRuntime() {
	syscall.Umask(0o077)
	fd := int(os.Stdin.Fd())
	if term.IsTerminal(fd) {
		if st, err := term.GetState(fd); err == nil {
			rt.termFd, rt.termState = fd, st
		}
	}
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		sig := <-ch
		fmt.Fprintf(os.Stderr, "\n==> interrupted (%v), cleaning up\n", sig)
		runCleanups()
		code := 130
		switch sig {
		case syscall.SIGTERM:
			code = 143
		case syscall.SIGHUP:
			code = 129
		}
		os.Exit(code)
	}()
}

// cmdOpts: how to run a child. Nil writers mean: stdout discarded, stderr to
// the user's terminal. env nil means the scrubbed parent environment.
type cmdOpts struct {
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
	rt.mu.Lock()
	exiting := rt.exiting
	rt.mu.Unlock()
	if exiting && !o.atExit {
		select {} // the signal handler is about to exit the process
	}
	c := exec.Command(name, args...)
	c.Stdin = o.stdin
	// A nil writer gives the child /dev/null itself, not a pipe: a child
	// that daemonizes (ssh -f for the control master) must not hold a pipe
	// that Wait would then wait on.
	if o.stdout != io.Discard {
		c.Stdout = o.stdout
	}
	switch o.stderr {
	case nil:
		c.Stderr = os.Stderr
	case io.Discard:
	default:
		c.Stderr = o.stderr
	}
	c.Env = o.env
	if c.Env == nil {
		c.Env = scrubbedEnv()
	}
	c.Dir = o.dir
	c.WaitDelay = 5 * time.Second
	err := c.Run()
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

func logf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "==> "+format+"\n", a...)
}

func warnf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "==> WARNING: "+format+"\n", a...)
}

// exitCode lets a command end with a specific status without "ERROR:".
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

// errCancelled: the user said no or backed out. Not an error.
var errCancelled = errors.New("cancelled")
