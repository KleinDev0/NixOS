package main

// Private directories of earlier runs that could not clean up after
// themselves (killed, crashed, power loss). A run holds a lock on a file in
// its directory for as long as it lives, so a lock that can be taken means
// that the run is over: its Proton Pass login is ended and its files removed.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	privatePrefix = "nixlxc."
	lockName      = "lock"
	sessionPrefix = "pass-session."
)

func tryLock(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

// lockPrivateDir makes the lock file, which stays locked until the process
// ends. It only gets its name once it is locked, so no other run ever sees
// one that this run doesn't hold yet.
func lockPrivateDir(dir string) (*os.File, error) {
	tmp := filepath.Join(dir, lockName+".new")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err = tryLock(f); err == nil {
		err = os.Rename(tmp, filepath.Join(dir, lockName))
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// removePrivateDir removes the lock file last, so that a later run can
// finish a removal that was cut short.
func removePrivateDir(dir string) error {
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if e.Name() != lockName {
			os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
	return os.RemoveAll(dir)
}

// cleanLeftovers does the work in the background and writes nothing to the
// terminal. Exiting waits for a logout that is under way, which has a time
// limit, and leaves the rest to the next run.
func cleanLeftovers() {
	stop, done := make(chan struct{}), make(chan struct{})
	addCleanup(func() {
		close(stop)
		<-done
	})
	go func() {
		defer close(done)
		// A bug here must not take the process down past its cleanups.
		defer func() { _ = recover() }()
		for _, base := range runtimeBases() {
			ents, _ := os.ReadDir(base)
			for _, e := range ents {
				if strings.HasPrefix(e.Name(), privatePrefix) {
					cleanLeftover(filepath.Join(base, e.Name()), stop)
				}
			}
		}
	}()
}

// cleanLeftover removes dir if it is the private directory of a run that is
// over.
func cleanLeftover(dir string, stop <-chan struct{}) {
	fi, err := os.Lstat(dir)
	if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		return
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Geteuid() {
		return
	}
	lock := filepath.Join(dir, lockName)
	f, err := os.OpenFile(lock, os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, fs.ErrNotExist) && time.Since(fi.ModTime()) > 24*time.Hour {
		// From a version without locks, which may still be running. rmdir
		// only removes an empty directory.
		_ = syscall.Rmdir(dir)
	}
	if err != nil {
		return
	}
	defer f.Close()
	if tryLock(f) != nil {
		return
	}
	// Another run may have removed the directory just before.
	locked, err1 := f.Stat()
	now, err2 := os.Lstat(lock)
	if err1 != nil || err2 != nil || !os.SameFile(locked, now) {
		return
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), sessionPrefix) {
			continue
		}
		select {
		case <-stop:
			return
		default:
			endPassSession(filepath.Join(dir, e.Name()), false)
		}
	}
	_ = removePrivateDir(dir)
}
