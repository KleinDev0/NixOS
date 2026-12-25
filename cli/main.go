// nixlxc deploys and manages the NixOS LXC containers defined in this repo on
// a Proxmox cluster, from the dev box, over root SSH. Run it with no
// arguments for a guided menu.
package main

import (
	"errors"
	"fmt"
	"os"
)

const usageText = `nixlxc: deploy and manage this repo's NixOS LXC containers on Proxmox.

Run it with no arguments for the guided menu. Every step also works directly:

  nixlxc                          guided menu
  nixlxc status                   every host's container across the cluster
  nixlxc deploy [--node N] [host...]
                                  create, configure and join containers
                                  (no host: choose from a list)
  nixlxc secrets [audit|fix|update] [target] [service...]
                                  audit: check the Proton Pass items (read-only)
                                  fix: fill in missing items/fields (editor token)
                                  update: re-enter fields (Enter keeps a value)
                                  target: a host, "common" or "all"
  nixlxc rotate [host]            push secrets again and restart services
  nixlxc join [--force] [host]    join a container to the tailnet
  nixlxc nas [--check]            mount the NAS datasets on every node
  nixlxc setup                    create or edit your local settings
  nixlxc help                     this text

Your settings (Proxmox entry node, NAS address) live in
  ${XDG_CONFIG_HOME:-~/.config}/nixlxc/config
on this machine, never in the repo. See docs/deploy.md.

nixlxc connects to Proxmox as root over SSH. If you have no SSH key set up,
ssh asks for the root password, once per node per run.
`

type usageError string

func (u usageError) Error() string { return "usage: nixlxc " + string(u) }

func usageErr(s string) error { return usageError(s) }

// App: the repo plus lazily loaded settings and cluster connection.
type App struct {
	repo *Repo
	cfg  *Config
	cl   *Cluster
}

// config loads the settings; when they're missing it walks through setup
// (interactive) or says how to create them.
func (a *App) config() (*Config, error) {
	if a.cfg != nil {
		return a.cfg, nil
	}
	c, err := loadConfig()
	if err != nil {
		return nil, err
	}
	if c == nil || c.PVEHost == "" {
		p, _ := configPath()
		if !isTerminal() {
			return nil, fmt.Errorf("there are no settings yet (%s). Run: nixlxc setup", p)
		}
		logf("There are no settings yet, so let's create them. You only need to do this once.")
		if err := a.cmdSetup(nil); err != nil {
			return nil, err
		}
		if a.cfg == nil {
			return nil, errCancelled
		}
		return a.cfg, nil
	}
	a.cfg = c
	return c, nil
}

func (a *App) cluster() (*Cluster, error) {
	if a.cl != nil {
		return a.cl, nil
	}
	cfg, err := a.config()
	if err != nil {
		return nil, err
	}
	cl, err := connectCluster(cfg)
	if err != nil {
		return nil, err
	}
	a.cl = cl
	return cl, nil
}

func main() {
	os.Exit(realMain(os.Args[1:]))
}

func realMain(args []string) int {
	setupRuntime()
	defer func() {
		if r := recover(); r != nil {
			runCleanups()
			panic(r)
		}
	}()
	err := dispatch(args)
	runCleanups()
	var code exitCode
	var uerr usageError
	switch {
	case err == nil, errors.Is(err, errCancelled), errors.Is(err, errQuit):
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
			fmt.Print(usageText)
			return nil
		}
	}
	repo, err := findRepo()
	if err != nil {
		return err
	}
	a := &App{repo: repo}
	if len(args) == 0 {
		return a.mainMenu()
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
	case "nas":
		return a.cmdNAS(args)
	case "setup":
		return a.cmdSetup(args)
	}
	fmt.Fprint(os.Stderr, usageText)
	return exitCode(2)
}

type menuEntry struct {
	cmd, label, detail string
}

var mainMenuEntries = []menuEntry{
	{"status", "Status", "See which hosts are deployed, and on which node"},
	{"deploy", "Deploy", "Create containers for hosts that aren't deployed yet"},
	{"secrets", "Secrets", "Check or fill in the Proton Pass items your hosts need"},
	{"rotate", "Rotate secrets", "Send updated secrets to a running container"},
	{"join", "Join the tailnet", "Connect a container to Headscale, or reconnect it"},
	{"nas", "NAS mounts", "Mount the NAS datasets on every node, or check them"},
	{"setup", "Settings", "Your Proxmox entry node and NAS address (kept on this machine)"},
}

func (a *App) mainMenu() error {
	if !isTerminal() {
		fmt.Fprint(os.Stderr, usageText)
		return errors.New("the menu needs an interactive terminal. Use one of the subcommands above instead")
	}
	fmt.Fprintf(os.Stderr, "\n  nixlxc manages this repo's NixOS containers on Proxmox.\n  Repo: %s\n", a.repo.Root)
	if c, err := loadConfig(); err == nil && c == nil {
		fmt.Fprintf(os.Stderr, "\n  This looks like your first run, so there are no settings yet.\n  Pick Settings, or pick any action and you'll be taken through setup first.\n")
	}
	for {
		var items []item
		for _, e := range mainMenuEntries {
			items = append(items, item{label: e.label, detail: e.detail})
		}
		i, err := pickOne("What would you like to do?", items, "")
		if err != nil || i < 0 {
			if errors.Is(err, errQuit) || i < 0 {
				return nil
			}
			return err
		}
		e := mainMenuEntries[i]
		var args []string
		if e.cmd == "nas" {
			j, err := pickOne("What would you like to do with the NAS mounts?", []item{
				{label: "Check", detail: "Show what's mounted on each node. Changes nothing"},
				{label: "Install or repair", detail: "Set up and start the mounts on every online node"},
			}, "go back")
			if err != nil {
				return nil
			}
			if j < 0 {
				continue
			}
			if j == 0 {
				args = []string{"--check"}
			}
		}
		err = a.run(e.cmd, args)
		var code exitCode
		switch {
		case err == nil, errors.Is(err, errCancelled):
		case errors.Is(err, errQuit):
			return nil
		case errors.As(err, &code):
		default:
			fmt.Fprintf(os.Stderr, "\nError: %v\n", err)
		}
		if _, err := readLine("\n  Press Enter to return to the menu. "); err != nil {
			return nil
		}
	}
}
