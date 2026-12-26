package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KleinDev0/NixOS/cli/state"
)

// A server blocks an address for a while after a few refused logins in a row
// (OpenSSH's PerSourcePenalties). The dashboard's reads all start at once, so
// together they may try only once.
func TestOneRefusedLogin(t *testing.T) {
	dir := t.TempDir()
	count := filepath.Join(dir, "count")
	fakeCommand(t, "ssh", "echo x >>'"+count+"'\necho 'root@pve1: Permission denied (publickey,password).' >&2\nexit 255\n")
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

// A control master ends when it is idle for a while or the connection breaks.
// With a password login, nothing gets in after that until the user logs in
// again, so nixlxc has to notice, and say so instead of failing each time.
func TestEndedMaster(t *testing.T) {
	dir := t.TempDir()
	// "up" is the master. Only one that may ask can log in.
	fakeCommand(t, "ssh", `d='`+dir+`'
echo "$*" >>"$d/log"
case "$*" in
*"-O check"*) [ -e "$d/up" ] ;;
*BatchMode=yes*ControlMaster=yes*) echo 'root@pve1: Permission denied (publickey,password).' >&2; exit 255 ;;
*ControlMaster=yes*) touch "$d/up" ;;
*) [ -e "$d/up" ] || { echo 'root@pve1: Permission denied (publickey,password).' >&2; exit 255; }; echo pve1 ;;
esac
`)
	ctx := context.Background()
	cl := newCluster(&Config{PVEHost: "pve1"}, false)
	fe := &recFrontend{}
	if err := cl.Connect(ctx, fe, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := cl.outputCtx(ctx, "", "true"); err != nil {
		t.Fatal(err)
	}
	end := func() {
		os.Remove(filepath.Join(dir, "up"))
		cl.mu.Lock()
		for k := range cl.masters {
			cl.masters[k] = time.Now().Add(-time.Hour)
		}
		cl.mu.Unlock()
	}
	end()
	for i := 0; i < 3; i++ {
		var ln *state.LoginNeeded
		if _, err := cl.outputCtx(ctx, "", "true"); !errors.As(err, &ln) {
			t.Fatalf("want a login to be asked for, got %v", err)
		}
	}
	log, _ := os.ReadFile(filepath.Join(dir, "log"))
	if n := strings.Count(string(log), "BatchMode=yes -o ConnectTimeout=10 -o ServerAliveInterval=30 -o ControlPath="); n == 0 {
		t.Error("the fake ssh saw other options than expected")
	}
	refused := 0
	for _, l := range strings.Split(string(log), "\n") {
		if strings.Contains(l, "BatchMode=yes") && strings.Contains(l, "ControlMaster=yes") {
			refused++
		}
	}
	if refused != 2 { // the first Connect's try, and one after the master ended
		t.Errorf("%d refused logins, want 2", refused)
	}
	// Logging in again works at once, whatever was refused a moment ago.
	if err := cl.Connect(ctx, fe, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := cl.outputCtx(ctx, "", "true"); err != nil || len(fe.whys) != 2 {
		t.Errorf("after logging in again: %v, asked %d times", err, len(fe.whys))
	}
}

// A refused login to one node says nothing about another, and line mode on a
// terminal always asks.
func TestRefusedLoginIsPerNode(t *testing.T) {
	fakeCommand(t, "ssh", `case "$*" in
*root@pve2*) echo 'root@pve2: Permission denied (publickey,password).' >&2; exit 255 ;;
*) echo pve1 ;;
esac
`)
	ctx := context.Background()
	cl := newCluster(&Config{PVEHost: "pve1"}, false)
	if err := cl.connect(ctx); err != nil {
		t.Fatal(err)
	}
	var ln *state.LoginNeeded
	if _, err := cl.outputCtx(ctx, "pve2", "true"); !errors.As(err, &ln) || ln.Node != "pve2" {
		t.Fatalf("pve2: %v", err)
	}
	for _, n := range []string{"", "pve1", "pve3"} {
		if _, err := cl.outputCtx(ctx, n, "true"); err != nil {
			t.Errorf("%q: %v", n, err)
		}
	}
	line := newCluster(&Config{PVEHost: "pve1"}, true)
	line.refused["root@pve1"] = refusal{time.Now(), ln}
	if err := line.connect(ctx); err != nil {
		t.Errorf("line mode: %v", err)
	}
}
