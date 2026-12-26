package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestMain keeps every test away from the real runtime directories, where a
// nixlxc in use has its files, and from pass-cli's own login.
func TestMain(m *testing.M) {
	if os.Getenv("NIXLXC_TEST_PANIC") != "" {
		os.Exit(panicLoggedIn()) // see TestPanicLogsOut
	}
	dir, err := os.MkdirTemp("/dev/shm", "test-nixlxc.")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	shmDir = dir
	os.Setenv("XDG_RUNTIME_DIR", dir)
	os.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	os.Unsetenv("PROTON_PASS_SESSION_DIR")
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
