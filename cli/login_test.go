package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/KleinDev0/NixOS/cli/state"
)

// A server blocks an address for a while after a few refused logins in a row
// (OpenSSH's PerSourcePenalties). The dashboard's reads all start at once, so
// together they may try only once.
func TestOneRefusedLogin(t *testing.T) {
	dir := t.TempDir()
	count := filepath.Join(dir, "count")
	script := "#!/bin/sh\necho x >>'" + count + "'\necho 'root@pve1: Permission denied (publickey,password).' >&2\nexit 255\n"
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	cl := newCluster(&Config{PVEHost: "pve1"}, false)
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var ln *state.LoginNeeded
			if err := cl.connect(context.Background()); !errors.As(err, &ln) {
				t.Errorf("want a login to be asked for, got %v", err)
			}
		}()
	}
	wg.Wait()
	b, _ := os.ReadFile(count)
	if n := strings.Count(string(b), "x"); n != 1 {
		t.Errorf("%d login attempts, want 1", n)
	}
}

func TestBlockedLoginSaysSo(t *testing.T) {
	cl := newCluster(&Config{PVEHost: "pve1"}, false)
	err := cl.sshError("", "kex_exchange_identification: Connection closed by remote host\nConnection closed by 192.0.2.10 port 22\n")
	if !strings.Contains(err.Error(), "blocks") || !strings.Contains(err.Error(), "wait") {
		t.Errorf("unhelpful: %v", err)
	}
}
