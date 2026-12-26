package main

// Where the hosts get this repo from: GitHub, or our own Gitea (hosts/gitea).
// repo.json says which; modules/auto-upgrade.nix reads the same file. `nixlxc
// git` moves everything from the first to the second.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/KleinDev0/NixOS/cli/state"
)

const (
	giteaHost      = "gitea"
	giteaSSHPort   = "2222" // hosts/gitea/default.nix
	repoSourceFile = "repo.json"
	sourceGitHub   = "github"
	sourceGitea    = "gitea"
)

type repoSource struct {
	Source string `json:"source"`
	GitHub string `json:"github"` // <owner>/<name> on each of them
	Gitea  string `json:"gitea"`
}

var reRepoName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*/[A-Za-z0-9][A-Za-z0-9_-]*$`)

func parseRepoSource(data []byte) (repoSource, error) {
	var s repoSource
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&s); err != nil {
		return s, fmt.Errorf("%s: %w", repoSourceFile, err)
	}
	if s.Source != sourceGitHub && s.Source != sourceGitea {
		return s, fmt.Errorf("%s: source must be %q or %q", repoSourceFile, sourceGitHub, sourceGitea)
	}
	for _, n := range []string{s.GitHub, s.Gitea} {
		if !reRepoName.MatchString(n) {
			return s, fmt.Errorf("%s: %q is not <owner>/<name>", repoSourceFile, printable(n))
		}
	}
	return s, nil
}

func (r *Repo) source() (repoSource, error) {
	b, err := os.ReadFile(filepath.Join(r.Root, repoSourceFile))
	if err != nil {
		return repoSource{}, err
	}
	return parseRepoSource(b)
}

// place: what to call it in a sentence.
func (s repoSource) place() string {
	if s.Source == sourceGitea {
		return "Gitea"
	}
	return "GitHub"
}

// giteaName: the name Gitea has on the tailnet, and in its certificate.
func (r *Repo) giteaName() (string, error) {
	s, err := r.tlsSettings()
	if err != nil {
		return "", err
	}
	return r.serviceName(s, giteaHost)
}

// rawURL: where a device downloads a file of the main branch. From Gitea over
// HTTP: a device that still has to get our root can't check HTTPS. On the
// tailnet that is encrypted, and the fingerprint is there to compare.
func (r *Repo) rawURL(file string) (string, error) {
	s, err := r.source()
	if err != nil {
		return "", err
	}
	if s.Source == sourceGitHub {
		return "https://raw.githubusercontent.com/" + s.GitHub + "/" + mainBranch + "/" + file, nil
	}
	name, err := r.giteaName()
	return "http://" + name + "/" + s.Gitea + "/raw/branch/" + mainBranch + "/" + file, err
}

// --- moving to Gitea -------------------------------------------------------------

// giteaProbe: the account and the repository are made. Prints Gitea's SSH host key.
const giteaProbe = "systemctl is-active --quiet gitea gitea-setup && cat /var/lib/gitea/data/ssh/gitea.ed25519.pub"

const (
	fetchCheck    = "nixlxc-fetch-repo --check" // modules/auto-upgrade.nix
	readHostFacts = "cat /etc/nixlxc/host.json" // modules/host-conf.nix
)

var reHostKey = regexp.MustCompile(`^ssh-ed25519 [A-Za-z0-9+/]+=*$`)

// sshTo: git's ssh, which never asks and accepts only the keys in that file.
func sshTo(knownHosts string) []string {
	return []string{"GIT_SSH_COMMAND=ssh -o BatchMode=yes -o ConnectTimeout=10 -o StrictHostKeyChecking=yes -o UserKnownHostsFile=" + shq(knownHosts)}
}

// followers: the hosts that upgrade themselves, by where they get the repo from.
type followers struct {
	gitea   []string
	github  []string
	unknown []string // not running, or built before they recorded it
	// stuck: they should get it from Gitea and can't reach it, so they keep
	// building from the copy they have.
	stuck []string
}

func (b *backend) followers(ctx context.Context, cl *Cluster) (*followers, error) {
	hosts, err := b.repo.Hosts()
	if err != nil {
		return nil, err
	}
	f := &followers{}
	for _, h := range hosts {
		c, err := b.repo.LoadConf(h)
		if err != nil {
			return nil, err
		}
		ct, ok, err := cl.index().Find(h)
		if err != nil {
			return nil, err
		}
		if offline(c) || !ok {
			continue
		}
		var facts struct {
			Repo string `json:"repo"`
		}
		if ct.Status == "running" {
			var out bytes.Buffer
			err := cl.run(ct.Node, ctCommand(ct.VMID, readHostFacts), cmdOpts{ctx: ctx, stdout: &out, stderr: io.Discard})
			if unreachable(err) {
				return nil, reachError(ct, err)
			}
			_ = json.Unmarshal(out.Bytes(), &facts)
		}
		switch facts.Repo {
		case sourceGitea:
			byName, byAddress, err := waysToGitea(ctx, cl, ct)
			if err != nil {
				return nil, err
			}
			if !byName && !byAddress {
				f.stuck = append(f.stuck, h)
			}
			f.gitea = append(f.gitea, h)
		case sourceGitHub:
			f.github = append(f.github, h)
		default:
			f.unknown = append(f.unknown, h)
		}
	}
	return f, nil
}

// waysToGitea asks the container which ways to Gitea work for it.
func waysToGitea(ctx context.Context, cl *Cluster, ct CT) (byName, byAddress bool, err error) {
	var out bytes.Buffer
	err = cl.run(ct.Node, ctCommand(ct.VMID, fetchCheck), cmdOpts{ctx: ctx, stdout: &out, stderr: io.Discard})
	if unreachable(err) {
		return false, false, reachError(ct, err)
	}
	works := strings.Fields(out.String())
	return contains(works, "name=yes"), contains(works, "address=yes"), nil
}

// PlanGit moves the repo to Gitea: this checkout, and every host. Once that is
// done it says which hosts have followed.
func (b *backend) PlanGit(ctx context.Context) (state.Plan, error) {
	p := state.Plan{Title: "Move this repo from GitHub to Gitea",
		Summary: "Hosts get their nightly upgrade from your own Gitea afterwards. GitHub gets one last push, which tells them to."}
	r := b.repo
	block := func(f string, a ...any) { p.Blockers = append(p.Blockers, fmt.Sprintf(f, a...)) }
	src, err := r.source()
	if err != nil {
		return p, err
	}
	name, err := r.giteaName()
	if err != nil {
		return p, err
	}
	url := "ssh://git@" + name + ":" + giteaSSHPort + "/" + src.Gitea + ".git"
	origin, err := r.git(ctx, "config", "--get", "remote.origin.url")
	if err != nil {
		return p, errors.New("this checkout has no remote called origin")
	}
	moved := origin == url

	cl, err := b.cluster(ctx)
	if err != nil {
		return p, err
	}
	if err := cl.refreshCtx(ctx); err != nil {
		return p, err
	}
	if moved && src.Source == sourceGitea {
		f, err := b.followers(ctx, cl)
		if err != nil {
			return p, err
		}
		p.Title = "This repo is on Gitea"
		switch {
		case len(f.stuck) > 0:
			p.Summary = "These hosts can't reach Gitea, so they get no changes: " + strings.Join(f.stuck, ", ") + ". Until they can, they only update the packages. Check that " + giteaHost + " runs. After a change of its name or of the domain, update these hosts on the Hosts tab."
		case len(f.github) > 0:
			p.Summary = "These hosts still follow GitHub: " + strings.Join(f.github, ", ") + ". They change over in their next nightly upgrade, or when you update them on the Hosts tab. Keep the GitHub repository until then."
		case len(f.unknown) > 0:
			p.Summary = "Not known where these hosts get their upgrade from: " + strings.Join(f.unknown, ", ") + ". Start them, or update them on the Hosts tab. Keep the GitHub repository until then."
		default:
			p.Summary = "Every host follows it: " + strings.Join(f.gitea, ", ") + ". None of them needs the GitHub repository any more, so you can make it private or delete it there."
		}
		return p, nil
	}

	// This checkout: main, committed, and nothing on GitHub that isn't here.
	if branch, _ := r.git(ctx, "symbolic-ref", "--short", "HEAD"); branch != mainBranch {
		block("This checkout is not on the branch %s, which is the one the hosts follow. Switch to it first.", mainBranch)
		return p, nil
	}
	if out, err := r.git(ctx, "status", "--porcelain", "--untracked-files=no"); err != nil {
		return p, err
	} else if out != "" {
		block("There are changes that are not committed. Commit them first.")
	}
	if !moved {
		if remotes, _ := r.git(ctx, "remote"); contains(strings.Fields(remotes), sourceGitHub) {
			if src.Source == sourceGitea {
				block("Gitea is called %s now, and this checkout still has its old address. Run: git remote set-url origin %s", name, url)
				return p, nil
			}
			block("This checkout already has another remote called %s. Rename it first.", sourceGitHub)
		}
		if _, err := r.git(ctx, "fetch", "--quiet", "origin", mainBranch); err != nil {
			return p, fmt.Errorf("reading the repo on GitHub failed: %w", err)
		}
		if _, err := r.git(ctx, "merge-base", "--is-ancestor", "origin/"+mainBranch, "HEAD"); err != nil {
			block("GitHub has commits that are not in this checkout. Pull them first.")
		}
	}

	// Gitea itself.
	ct, blocker, err := runningCT(ctx, cl, giteaHost)
	if err != nil {
		return p, err
	}
	if blocker != "" {
		block("%s Set it up on the Certs tab: update the CA first, then do the step for %s.", blocker, giteaHost)
		return p, nil
	}
	var out bytes.Buffer
	err = cl.run(ct.Node, ctCommand(ct.VMID, giteaProbe), cmdOpts{ctx: ctx, stdout: &out, stderr: io.Discard})
	if unreachable(err) {
		return p, reachError(ct, err)
	}
	f := strings.Fields(out.String())
	if err != nil || len(f) < 2 || !reHostKey.MatchString(f[0]+" "+f[1]) {
		block("Gitea runs in container %s, but its account and repository are not made yet. journalctl -u gitea-setup in the container says why.", ct.VMID)
		return p, nil
	}
	known := "[" + name + "]:" + giteaSSHPort + " " + f[0] + " " + f[1]

	// Every host has to get there before it is told to.
	hosts, err := r.Hosts()
	if err != nil {
		return p, err
	}
	var ways []string
	for _, h := range hosts {
		c, err := r.LoadConf(h)
		if err != nil {
			return p, err
		}
		ct, ok, err := cl.index().Find(h)
		if err != nil {
			return p, err
		}
		if offline(c) || !ok {
			continue
		}
		if ct.Status != "running" {
			block("%s is not running, so nixlxc can't check that it reaches Gitea. Start it first.", h)
			continue
		}
		byName, byAddress, err := waysToGitea(ctx, cl, ct)
		if err != nil {
			return p, err
		}
		switch {
		case byName && byAddress:
			ways = append(ways, h+" over the tailnet, or else the certificate network")
		case byAddress:
			ways = append(ways, h+" over the certificate network")
		case byName:
			ways = append(ways, h+" over the tailnet")
			p.Warnings = append(p.Warnings, h+" reaches Gitea over the tailnet only. Update it on the Hosts tab to give it the certificate network as a second way.")
		default:
			block("%s can't get the repo from Gitea yet. Update it on the Hosts tab (u) first. If that is done, check on the Certs tab that %s has its certificate.", h, giteaHost)
		}
	}

	// And this computer, which pushes to it.
	dir, err := privateSubdir("gitea.")
	if err != nil {
		return p, err
	}
	defer os.RemoveAll(dir)
	kh := filepath.Join(dir, "known_hosts")
	if err := os.WriteFile(kh, []byte(known+"\n"), 0o600); err != nil {
		return p, err
	}
	there, err := r.gitEnv(ctx, sshTo(kh), "ls-remote", url, "refs/heads/"+mainBranch)
	if errors.Is(err, errCancelled) {
		return p, err
	}
	if err != nil {
		block("This computer can't log in to Gitea at %s, port %s (%s). It has to be on the tailnet, and ssh has to offer the key whose public half is in Proton Pass (admin-ssh), without asking: load it into your SSH agent.", name, giteaSSHPort, printable(err.Error()))
	} else if at, _, _ := strings.Cut(there, "\t"); at != "" {
		if _, err := r.git(ctx, "merge-base", "--is-ancestor", at, "HEAD"); err != nil {
			block("Gitea has commits that are not in this checkout, so nothing is pushed over them.")
		}
	}

	step := func(target, action, detail string) {
		p.Steps = append(p.Steps, state.PlanStep{Target: target, Action: action, Detail: detail})
	}
	userKnown, haveKey := knownHostsHas(known)
	if !haveKey {
		step("This computer", "Trust Gitea's SSH key", "Adds it to "+userKnown+". It was read inside the container, so it is the right one.")
	}
	if src.Source != sourceGitea {
		step("The repo", "Set the source to Gitea", "In "+repoSourceFile+", as a commit on "+mainBranch+".")
	}
	step("Gitea", "Push "+mainBranch, "To "+url+".")
	if !moved {
		step("GitHub", "Push "+mainBranch+" one last time", "The hosts still read it there tonight, and find that they have to go to Gitea from then on.")
		step("This checkout", "Make Gitea its origin", "The GitHub one is kept as a remote called "+sourceGitHub+". Other worktrees of this checkout change with it.")
		if ahead, _ := r.git(ctx, "log", "--format=%h %s", "origin/"+mainBranch+"..HEAD"); ahead != "" {
			p.Warnings = append(p.Warnings, "Every host also takes over what was not pushed before: "+strings.ReplaceAll(ahead, "\n", "; ")+".")
		}
	}
	if len(ways) > 0 {
		step("The hosts", "Nothing now", "They all reach Gitea: "+strings.Join(ways, "; ")+".")
	}
	p.Warnings = append(p.Warnings, "Keep the GitHub repository for now. Run nixlxc git again tomorrow: it says when no host needs it any more.")
	if len(p.Blockers) > 0 {
		return p, nil
	}
	p.Run = b.runner(func(ctx context.Context) error {
		if !haveKey {
			if err := addKnownHost(userKnown, known); err != nil {
				return err
			}
		}
		if src.Source != sourceGitea {
			stepf("Setting the source to Gitea")
			src.Source = sourceGitea
			data, _ := json.MarshalIndent(src, "", "  ")
			if err := os.WriteFile(filepath.Join(r.Root, repoSourceFile), append(data, '\n'), 0o644); err != nil {
				return err
			}
			if problem := r.commitFiles(ctx, "Hosts follow Gitea instead of GitHub", repoSourceFile); problem != "" {
				return errors.New(problem)
			}
		}
		stepf("Pushing to Gitea")
		if _, err := r.gitEnv(ctx, sshTo(userKnown), "push", "--quiet", url, "HEAD:refs/heads/"+mainBranch); err != nil {
			return fmt.Errorf("pushing to Gitea failed: %w. The hosts still follow GitHub. Run this again after fixing it", err)
		}
		if moved {
			return nil
		}
		stepf("Pushing to GitHub")
		if problem := r.push(ctx); problem != "" {
			return fmt.Errorf("GitHub: %s The hosts still follow GitHub as it was. Run this again after fixing it", problem)
		}
		stepf("Making Gitea the origin")
		for _, a := range [][]string{
			{"remote", "rename", "origin", sourceGitHub},
			{"remote", "add", "origin", url},
			{"fetch", "--quiet", "origin"},
			{"remote", "set-head", "origin", mainBranch},
			{"branch", "--quiet", "--set-upstream-to=origin/" + mainBranch, mainBranch},
		} {
			if _, err := r.gitEnv(ctx, sshTo(userKnown), a...); err != nil {
				return fmt.Errorf("both pushes worked, but git %s failed: %w", strings.Join(a[:2], " "), err)
			}
		}
		logf("done: the hosts change over in their next nightly upgrade")
		return nil
	})
	return p, nil
}

// knownHostsHas: the user's known_hosts file, and whether that line is in it.
func knownHostsHas(line string) (file string, ok bool) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", false
	}
	file = filepath.Join(home, ".ssh", "known_hosts")
	b, _ := os.ReadFile(file)
	return file, contains(strings.Split(string(b), "\n"), line)
}

func addKnownHost(file, line string) error {
	if file == "" {
		return errors.New("there is no home directory to keep Gitea's SSH key in")
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	old, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(old) > 0 && !bytes.HasSuffix(old, []byte("\n")) {
		line = "\n" + line
	}
	f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(line + "\n")
	return errors.Join(err, f.Close())
}

// fetchOrigin updates what git knows of the origin. It gives up after a while:
// the caller works with what was last fetched.
func (r *Repo) fetchOrigin(ctx context.Context, refs ...string) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	_, _ = r.git(ctx, append([]string{"fetch", "--quiet", "origin"}, refs...)...)
}

// cmdGit: nixlxc git
func (a *App) cmdGit(args []string) error {
	if len(args) > 0 {
		return usageErr("git")
	}
	if _, err := a.config(); err != nil {
		return err
	}
	p, err := a.b.PlanGit(context.Background())
	if err != nil {
		return err
	}
	return a.runPlan(p, true)
}
