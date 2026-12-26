// nixlxc deploys and manages the NixOS LXC containers defined in this repo on
// a Proxmox cluster, from the dev box, over root SSH. Run it with no
// arguments for the full-screen dashboard (package tui); the subcommands are
// plain line mode.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	tea "charm.land/bubbletea/v2"

	"github.com/KleinDev0/NixOS/cli/tui"
)

const usageText = `nixlxc deploys and manages this repo's NixOS LXC containers on Proxmox.

Run nixlxc with no arguments to open the dashboard. It shows your hosts, the
Proton Pass items their secrets come from, the NAS mounts on every node and
your local settings, each on its own tab. Reading never changes anything:
every change is first shown as a plan, and only happens once you accept it.
Press ? in the dashboard to see its keys.

These open the dashboard on a particular tab:

  nixlxc setup        opens it on Settings.
  nixlxc secrets      opens it on Secrets.
  nixlxc deploy, nixlxc rotate and nixlxc join, without a host, open it on
  Hosts.

These work without the dashboard, also in scripts:

  nixlxc status
      Shows every host's container across the cluster.
  nixlxc deploy [--node <node>] <host>...
      Creates and sets up a container for each host that is not deployed
      yet, on the entry node unless you name another. It shows the plan and
      asks before it changes anything.
  nixlxc secrets audit <target>
      Checks the Proton Pass items the target's secrets come from. It only
      reads.
  nixlxc secrets fix <target>
      Asks for every value that is missing and stores it.
  nixlxc secrets update <target> [<service>...]
      Asks for a new value for every field, and Enter keeps a value.
      All three log in to Proton Pass first, with your browser or with an
      access token. The target is a host, common (the secrets every host
      gets) or all.
  nixlxc rotate <host>
      Sends a host's secrets to its container again and restarts the
      services that read them.
  nixlxc join [--force] <host>
      Joins a running container to the tailnet. With --force it logs the
      container out first and registers it again.
  nixlxc update <host>
      Switches a running container to the configuration in this repo and
      adds the mounts it lacks. It shows the plan and asks first.
  nixlxc nas [--check]
      Shows the NAS mounts on every node, then offers to set up what is
      missing and to create missing .nas markers. With --check it only
      shows them.
  nixlxc git
      Moves this repo, and the hosts' nightly upgrades, from GitHub to your
      own Gitea. It checks first that every host can reach it, shows the
      plan and asks. Afterwards it says which hosts have changed over.
  nixlxc help
      Shows this text.
  nixlxc help api
      Shows how to create a read-only Proxmox API token for the cluster view.

Your settings (the Proxmox entry node and the NAS address) are kept on this
machine, never in the repo, in ${XDG_CONFIG_HOME:-~/.config}/nixlxc/config.
Change them on the dashboard's Settings tab. See docs/deploy.md.

nixlxc connects to Proxmox as root over SSH. If you have no SSH key set up,
ssh asks for root's password, once per node per run.

The cluster view (the Hosts tab and nixlxc status) can instead be read
through the Proxmox API with a read-only token. Run nixlxc help api to see
how to create one.
`

type usageError string

func (u usageError) Error() string { return "usage: nixlxc " + string(u) }

func usageErr(s string) error { return usageError(s) }

// App: line mode. The repo, lazily loaded settings, and the backend the
// subcommands share with the dashboard.
type App struct {
	repo *Repo
	cfg  *Config
	b    *backend
}

// config loads the settings, or says how to create them.
func (a *App) config() (*Config, error) {
	if a.cfg != nil {
		return a.cfg, nil
	}
	c, err := loadConfig()
	if err != nil {
		return nil, err
	}
	if c == nil || c.PVEHost == "" {
		return nil, fmt.Errorf("there are no settings yet (%s). Run nixlxc setup to create them", settingsPathForMsg())
	}
	a.cfg = c
	return c, nil
}

func (a *App) cluster() (*Cluster, error) {
	if _, err := a.config(); err != nil {
		return nil, err
	}
	return a.b.cluster(context.Background())
}

func main() {
	os.Exit(realMain(func() error { return dispatch(os.Args[1:]) }))
}

// realMain runs the command and cleans up after it, however it ends.
func realMain(run func() error) int {
	setupRuntime()
	defer func() {
		if r := recover(); r != nil {
			runCleanups()
			panic(r)
		}
	}()
	err := run()
	if signalled() {
		// The signal handler is cleaning up and sets the exit status.
		select {}
	}
	runCleanups()
	var code exitCode
	var uerr usageError
	switch {
	case err == nil, errors.Is(err, errCancelled):
		return 0
	case errors.As(err, &code):
		return int(code)
	case errors.As(err, &uerr):
		fmt.Fprintln(os.Stderr, uerr.Error())
		return 2
	}
	fmt.Fprintf(os.Stderr, "Error: %v\n", err)
	return 1
}

func dispatch(args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "-h", "--help", "help":
			if len(args) == 2 && args[1] == "api" {
				fmt.Print(apiTokenHelp())
				return nil
			}
			fmt.Print(usageText)
			return nil
		}
	}
	repo, err := findRepo()
	if err != nil {
		return err
	}
	cleanLeftovers()
	a := &App{repo: repo, b: newLineBackend(repo)}
	if len(args) == 0 {
		if !dashboardPossible() {
			fmt.Fprint(os.Stderr, usageText)
			return errors.New("the dashboard needs an interactive terminal. Use one of the commands above instead")
		}
		return a.dashboard(tui.TabHosts)
	}
	return a.run(args[0], args[1:])
}

func (a *App) run(cmd string, args []string) error {
	switch cmd {
	case "status":
		return a.cmdStatus(args)
	case "deploy":
		return a.cmdDeploy(args)
	case "secrets":
		return a.cmdSecrets(args)
	case "rotate":
		return a.cmdRotate(args)
	case "join":
		return a.cmdJoin(args)
	case "update":
		return a.cmdUpdate(args)
	case "git":
		return a.cmdGit(args)
	case "nas":
		return a.cmdNAS(args)
	case "setup":
		if len(args) > 0 {
			return usageErr("setup")
		}
		if !dashboardPossible() {
			return usageErr("setup   (it opens the dashboard, which needs an interactive terminal. Without one, edit " + settingsPathForMsg() + " directly)")
		}
		return a.dashboard(tui.TabSettings)
	}
	fmt.Fprint(os.Stderr, usageText)
	return exitCode(2)
}

// dashboard runs the full-screen UI on tab until the user quits. The
// process's cleanups (the private directory, ssh control masters, the Proton
// Pass session) still run in realMain afterwards, on every way out: quit, an
// error, a panic inside the UI (Bubble Tea restores the terminal and
// returns it as an error) and a signal (the handler in run.go stops the UI
// first, so the terminal is restored before anything is printed).
func (a *App) dashboard(tab tui.Tab) error {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	done := make(chan struct{})
	setUIHook(stop, done)
	b := newBackend(a.repo)
	err := tui.Run(b, tui.Options{Tab: tab, Context: ctx})
	setUIOwnsTerminal(false)
	setUIHook(nil, nil)
	close(done)
	if errors.Is(err, tea.ErrProgramPanic) {
		return errors.New("the dashboard stopped because of an internal error. The details are printed above")
	}
	return err
}
