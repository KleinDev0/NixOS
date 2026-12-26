package main

// nixlxc git: moving the repo from GitHub to Gitea, against the stub cluster.
// Two local bare repositories stand in for the servers.
// NIXLXC_E2E=1 go test -run E2EGit

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KleinDev0/NixOS/cli/state"
)

func TestE2EGit(t *testing.T) {
	e := setupEnv(t)
	work := filepath.Dir(e.repo)
	gitea := filepath.Join(work, "gitea.git")
	const url = "ssh://git@git.c2:2222/klein/nixos-configs.git"
	run(t, ".", "cp", "-r", filepath.Join("..", "hosts", "gitea"), filepath.Join(e.repo, "hosts"))
	run(t, e.repo, "git", "add", "-A")
	run(t, e.repo, "git", "commit", "-q", "-m", "gitea")
	run(t, e.repo, "git", "push", "-q", "origin", "main")
	run(t, e.repo, "git", "remote", "set-head", "origin", "main")
	run(t, work, "git", "init", "-q", "--bare", "-b", "main", "gitea.git")
	// The address nixlxc uses leads to the local repository.
	e.env = append(e.env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=url."+gitea+".insteadOf", "GIT_CONFIG_VALUE_0="+url)

	b, _ := e.inProcess(t)
	ctx := context.Background()
	git := func(args ...string) string { t.Helper(); return strings.TrimSpace(run(t, e.repo, "git", args...)) }
	ct := func(id, name, status string) {
		writeJSONFile(t, filepath.Join(e.stub, "cts", id+".json"), map[string]any{"vmid": id2n(id), "name": name, "node": "pve1", "status": status})
	}
	inCT := func(id, file, s string) { writeFile(t, filepath.Join(e.stub, "ctfs", id, file), s) }
	plan := func() state.Plan {
		t.Helper()
		p, err := b.PlanGit(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	blocked := func(want string) {
		t.Helper()
		p := plan()
		if s := strings.Join(p.Blockers, " "); p.Run != nil || !strings.Contains(s, want) {
			t.Fatalf("not blocked by %q: %q", want, p.Blockers)
		}
	}
	before := git("rev-parse", "HEAD")

	blocked("Set it up on the Certs tab")
	ct("110", "gitea", "running")
	ct("111", "music", "running")
	blocked("account and repository are not made yet")
	inCT("110", "var/lib/gitea/data/ssh/gitea.ed25519.pub", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFAKE\n")
	// headscale (100) and music were not updated yet; ca doesn't count.
	inCT("110", "reaches-gitea", "name=yes\naddress=yes\n")
	blocked("headscale can't get the repo from Gitea yet")
	inCT("100", "reaches-gitea", "name=no\naddress=yes\n")
	inCT("111", "reaches-gitea", "name=no\naddress=no\n")
	blocked("music can't get the repo from Gitea yet")
	inCT("111", "reaches-gitea", "name=yes\naddress=yes\n")
	ct("111", "music", "stopped")
	blocked("music is not running")
	ct("111", "music", "running")

	f := filepath.Join(e.repo, "hosts", "music", "default.nix")
	orig := readFile(t, f)
	writeFile(t, f, orig+"# changed\n")
	blocked("not committed")
	writeFile(t, f, orig)

	// Someone else's commit there is never overwritten.
	other := filepath.Join(work, "other")
	run(t, work, "git", "clone", "-q", filepath.Join(work, "origin.git"), other)
	run(t, other, "git", "commit", "-q", "--allow-empty", "-m", "other")
	run(t, other, "git", "push", "-q", gitea, "HEAD:refs/heads/main")
	blocked("Gitea has commits that are not in this checkout")
	run(t, gitea, "git", "update-ref", "-d", "refs/heads/main")

	// Looking changed nothing.
	kh := filepath.Join(work, ".ssh", "known_hosts")
	if _, err := os.Stat(kh); err == nil {
		t.Error("known_hosts was written by a plan")
	}
	if git("rev-parse", "HEAD") != before || git("status", "--porcelain") != "" {
		t.Error("the checkout was changed by a plan")
	}

	p := plan()
	if p.Run == nil {
		t.Fatalf("blocked: %q", p.Blockers)
	}
	var steps []string
	for _, s := range p.Steps {
		steps = append(steps, s.Target+": "+s.Action+" "+s.Detail)
	}
	mustContain(t, strings.Join(steps, "\n"), "Trust Gitea's SSH key", "one last time",
		"headscale over the certificate network; music over the tailnet, or else the certificate network")
	if err := p.Run(ctx, &recProgress{}); err != nil {
		t.Fatal(err)
	}
	head := git("rev-parse", "HEAD")
	if head == before || git("show", "--format=", "--name-only", "HEAD") != repoSourceFile {
		t.Error("not exactly one commit, of repo.json")
	}
	mustContain(t, git("show", "HEAD:"+repoSourceFile), `"source": "gitea"`, `"github": "KleinDev0/NixOS"`)
	for _, d := range []string{gitea, filepath.Join(work, "origin.git")} {
		if got := strings.TrimSpace(run(t, d, "git", "rev-parse", "main")); got != head {
			t.Errorf("%s is at %s, not at %s", d, got, head)
		}
	}
	if got := git("config", "--get", "remote.origin.url"); got != url {
		t.Errorf("origin: %s", got)
	}
	if got := git("rev-parse", "origin/HEAD", "github/main"); got != head+"\n"+head {
		t.Errorf("remotes: %s", got)
	}
	if got := readFile(t, kh); got != "[git.c2]:2222 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFAKE\n" {
		t.Errorf("known_hosts: %q", got)
	}

	// Afterwards it says who has followed, and only then that GitHub can go.
	says := func(want string) {
		t.Helper()
		if p := plan(); p.Run != nil || len(p.Blockers) > 0 || !strings.Contains(p.Summary, want) {
			t.Errorf("want %q: %+v", want, p)
		}
	}
	inCT("100", "etc/nixlxc/host.json", `{"repo":"github"}`)
	inCT("110", "etc/nixlxc/host.json", `{"repo":"gitea"}`)
	says("still follow GitHub: headscale.")
	inCT("100", "etc/nixlxc/host.json", `{"repo":"gitea"}`)
	says("Not known where these hosts get their upgrade from: music.")
	inCT("111", "etc/nixlxc/host.json", `{"repo":"gitea"}`)
	says("you can make it private or delete it")
	inCT("111", "reaches-gitea", "name=no\naddress=no\n")
	says("These hosts can't reach Gitea, so they get no changes: music.")
	inCT("111", "reaches-gitea", "name=yes\naddress=yes\n")

	// Its name changed since.
	git("remote", "set-url", "origin", "ssh://git@old.c2:2222/klein/nixos-configs.git")
	blocked("git remote set-url origin " + url)
	git("remote", "set-url", "origin", url)

	// Updates come from the checkout now, whether GitHub is public or not.
	t.Setenv("STUB_PUBLIC", "1")
	src, err := decideRebuildSource(ctx, b.repo, []string{"music"})
	if err != nil || src.mode != "local" || len(src.unpushed) > 0 {
		t.Errorf("rebuild source: %+v %v", src, err)
	}
	writeFile(t, f, orig+"# changed\n")
	src, err = decideRebuildSource(ctx, b.repo, []string{"music"})
	if err != nil || !strings.Contains(unpushedWarning(src), "Not the same on Gitea: hosts/music/default.nix.") {
		t.Errorf("rebuild source: %+v %v", src, err)
	}
	if u, err := b.repo.rawURL(rootDERFile); err != nil || u != "http://git.c2/klein/nixos-configs/raw/branch/main/certs/root.cer" {
		t.Errorf("%s %v", u, err)
	}
}

func id2n(id string) (n int) {
	for _, c := range id {
		n = n*10 + int(c-'0')
	}
	return n
}
