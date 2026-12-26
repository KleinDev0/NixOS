package main

// Hosts without a network of their own (OFFLINE=yes in container.conf: the
// CA). Their system is built on this machine and copied into the container
// through Proxmox, so they never need the internet, not even for the first
// deploy. They can't upgrade themselves either: updating them with nixlxc is
// how they get security fixes, so the base nixpkgs is moved to the latest
// stable commit, as the other hosts do every night.

import (
	"bytes"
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

// baseNixpkgs: the same as in modules/auto-upgrade.nix.
const baseNixpkgs = "github:NixOS/nixpkgs/nixos-26.11"

var reStorePath = regexp.MustCompile(`^/nix/store/[0-9a-z]{32}-[A-Za-z0-9+._?=-]+$`)

func offline(c ContainerConf) bool { return c["OFFLINE"] == "yes" }

// offlineBuildStep comes before anything on Proxmox changes, so a build that
// fails leaves nothing half-made.
func offlineBuildStep(h string) state.PlanStep {
	return state.PlanStep{Target: "This machine", Action: "Build " + h + "'s system", Detail: "With the latest stable packages. The container has no internet, so it can't do this itself."}
}

func offlineSwitchStep(h string) state.PlanStep {
	return state.PlanStep{Target: h, Action: "Copy the system in and switch to it", Detail: "Through Proxmox; the container needs no network for it."}
}

// buildOffline builds the systems of the offline ones among the hosts, while
// the connection to the node stays open.
func buildOffline(r *Repo, cl *Cluster, src rebuildSource, node string, hosts []string, confs map[string]ContainerConf) (map[string]string, error) {
	systems := map[string]string{}
	for _, h := range hosts {
		if !offline(confs[h]) {
			continue
		}
		stepf("Building %s's system on this machine", h)
		stop := cl.keepAlive(node)
		out, err := buildHere(r, src, h)
		stop()
		if err != nil {
			return nil, err
		}
		systems[h] = out
	}
	return systems, nil
}

// waitShell waits until commands can run in a container that has no network
// to wait for.
func waitShell(cl *Cluster, vmid string) error {
	logf("waiting for %s to start", vmid)
	for i := 0; i < 60; i++ {
		if cl.ctExec(vmid, "systemctl is-active --quiet basic.target && nix-store --version", cmdOpts{stdout: io.Discard, stderr: io.Discard}) == nil {
			return nil
		}
		if opCancelled() {
			return errCancelled
		}
		sleepOp(2 * time.Second)
	}
	return fmt.Errorf("container %s did not finish starting in 2 minutes", vmid)
}

func waitReady(cl *Cluster, vmid string, c ContainerConf) error {
	if offline(c) {
		return waitShell(cl, vmid)
	}
	return waitDNS(cl, vmid)
}

// switchCT gives the container the repo's configuration. out: the system
// buildOffline made for an offline host.
func switchCT(r *Repo, cl *Cluster, src rebuildSource, host, vmid string, c ContainerConf, out string) error {
	if !offline(c) {
		return rebuildCT(r, cl, src, host, vmid)
	}
	if err := copyClosure(cl, vmid, out); err != nil {
		return err
	}
	logf("%s: switching to %s", host, out)
	cmd := "nix-env -p /nix/var/nix/profiles/system --set " + shq(out) + " && " + shq(out+"/bin/switch-to-configuration") + " switch 2>&1"
	if err := cl.ctExec(vmid, cmd, cmdOpts{stdout: rawOut()}); err != nil {
		return err
	}
	_ = cl.ctExec(vmid, "hostname -F /etc/hostname", cmdOpts{stderr: io.Discard})
	return nil
}

// buildHere builds the host's system on this machine and returns its path.
func buildHere(r *Repo, src rebuildSource, host string) (string, error) {
	flake := src.flakeBase
	if src.mode == "local" {
		// The same snapshot a container would get: tracked files only.
		d, err := privateSubdir("build.")
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(d)
		tar := filepath.Join(d, "src.tar")
		if err := runCmd("git", []string{"archive", "--format=tar", "--output=" + tar, src.rev}, cmdOpts{dir: r.Root}); err != nil {
			return "", errors.New("git archive failed")
		}
		tree := filepath.Join(d, "src")
		if err := os.Mkdir(tree, 0o700); err != nil {
			return "", err
		}
		if err := runCmd("tar", []string{"-xf", tar, "-C", tree}, cmdOpts{}); err != nil {
			return "", errors.New("unpacking the checkout failed")
		}
		flake = "path:" + tree
	}
	logf("%s: building its system on this machine (this can take a while)", host)
	var out bytes.Buffer
	err := runCmd("nix", []string{"--extra-experimental-features", "nix-command flakes", "build", "--no-link", "--print-out-paths",
		"--override-input", "nixpkgs", baseNixpkgs, "--no-write-lock-file",
		flake + "#nixosConfigurations." + host + ".config.system.build.toplevel"},
		cmdOpts{stdout: &out, stderr: rawOut()})
	if err != nil {
		if errors.Is(err, errCancelled) {
			return "", err
		}
		return "", fmt.Errorf("building %s on this machine failed", host)
	}
	p := strings.TrimSpace(out.String())
	if !reStorePath.MatchString(p) {
		return "", fmt.Errorf("nix build printed an unexpected path: %q", printable(p))
	}
	return p, nil
}

func parseStorePaths(b []byte) ([]string, error) {
	var out []string
	for _, l := range strings.Fields(string(b)) {
		if !reStorePath.MatchString(l) {
			return nil, fmt.Errorf("unexpected store path: %q", printable(l))
		}
		out = append(out, l)
	}
	return out, nil
}

// copyClosure copies what the container lacks of out's closure into its
// store. The paths go over stdin: there are too many for a command line.
func copyClosure(cl *Cluster, vmid, out string) error {
	var b bytes.Buffer
	if err := runCmd("nix-store", []string{"--query", "--requisites", out}, cmdOpts{stdout: &b}); err != nil {
		return errors.New("listing what the system consists of failed")
	}
	all, err := parseStorePaths(b.Bytes())
	if err != nil {
		return err
	}
	var m bytes.Buffer
	if err := cl.ctExec(vmid, "xargs nix-store --check-validity --print-invalid", cmdOpts{stdin: strings.NewReader(strings.Join(all, "\n") + "\n"), stdout: &m}); err != nil {
		return errors.New("comparing the container's store with this machine's failed")
	}
	missing, err := parseStorePaths(m.Bytes())
	if err != nil {
		return err
	}
	if len(missing) == 0 {
		logf("the container already has everything")
		return nil
	}
	logf("copying %d of %d packages into the container", len(missing), len(all))
	// --export keeps the order it is given, and --import needs references
	// first. --requisites lists them in that order.
	d, err := privateSubdir("export.")
	if err != nil {
		return err
	}
	defer os.RemoveAll(d)
	list := filepath.Join(d, "paths")
	if err := os.WriteFile(list, []byte(strings.Join(missing, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	pr, pw := io.Pipe()
	exported := make(chan error, 1)
	go func() {
		err := runCmd("sh", []string{"-c", `exec nix-store --export $(cat "$1")`, "nixlxc-export", list}, cmdOpts{stdout: pw})
		if err != nil {
			err = errors.New("reading the packages from this machine's store failed")
		}
		pw.CloseWithError(err)
		exported <- err
	}()
	err = cl.ctExec(vmid, "nix-store --import >/dev/null", cmdOpts{stdin: pr})
	pr.CloseWithError(errors.New("the copy stopped"))
	xerr := <-exported
	switch {
	case errors.Is(err, errCancelled), opCancelled():
		return errCancelled
	case err != nil:
		return errors.New("copying the system into the container failed")
	}
	return xerr
}
