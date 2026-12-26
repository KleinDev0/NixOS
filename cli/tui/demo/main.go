// Command demo runs the nixlxc terminal UI against the fake backend, with
// made-up data in every state. It never contacts anything.
//
//	go run ./tui/demo [-tab hosts|secrets|nas|settings] [-first-run] [-entry-login] [-session viewer|editor] [-speed 1] [-ascii] [-api none|ok|mismatch|untrusted|rejected]
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/KleinDev0/NixOS/cli/state"
	"github.com/KleinDev0/NixOS/cli/tui"
	"github.com/KleinDev0/NixOS/cli/tui/fakebackend"
)

func main() {
	tab := flag.String("tab", "hosts", "the tab to open on: hosts, secrets, nas or settings")
	firstRun := flag.Bool("first-run", false, "start without a settings file")
	entryLogin := flag.Bool("entry-login", false, "the entry node needs a login before the cluster can be read")
	session := flag.String("session", "", "start with a Proton Pass session: viewer or editor")
	speed := flag.Float64("speed", 1, "how long the pretend reads and plans take (0 is instant, 2 is twice as slow)")
	ascii := flag.Bool("ascii", false, "use plain ASCII symbols")
	api := flag.String("api", "", "the Proxmox API scenario: none (the default: no token, read over SSH), ok, mismatch, untrusted or rejected")
	flag.Parse()
	if *api == "none" {
		*api = ""
	}

	t, ok := tui.ParseTab(*tab)
	if !ok {
		fmt.Fprintf(os.Stderr, "unknown tab %q: use hosts, secrets, nas or settings\n", *tab)
		os.Exit(2)
	}
	b := fakebackend.New(fakebackend.Options{
		Delay:           *speed,
		FirstRun:        *firstRun,
		EntryNeedsLogin: *entryLogin,
		Session:         state.Role(*session),
		API:             *api,
		CAKey:           true,
	})
	if err := tui.Run(b, tui.Options{Tab: t, ASCII: *ascii}); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
