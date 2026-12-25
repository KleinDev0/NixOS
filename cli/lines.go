package main

// Line mode: plans, snapshots and tables as plain text on stderr.

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/KleinDev0/NixOS/cli/state"
)

// runPlan prints the plan, stops on blockers, asks y/N when ask is set,
// logs in to Proton Pass if the plan needs it, and runs it.
func (a *App) runPlan(p state.Plan, ask bool) error {
	printPlan(os.Stderr, p)
	if len(p.Blockers) > 0 {
		return exitCode(1)
	}
	if p.Run == nil {
		return nil
	}
	if ask && !confirm("  "+p.Title+"?") {
		logf("cancelled")
		return nil
	}
	if err := a.b.lineLogin(p.NeedsRole); err != nil {
		return err
	}
	return p.Run(context.Background(), lineProgress{})
}

// printPlan: title, summary, steps, warnings and blockers.
func printPlan(w io.Writer, p state.Plan) {
	fmt.Fprintf(w, "\n  %s\n", p.Title)
	if p.Summary != "" {
		fmt.Fprintf(w, "%s\n", wrap(p.Summary, "  ", 76))
	}
	if len(p.Steps) > 0 {
		tw := 0
		for _, s := range p.Steps {
			tw = max(tw, len(s.Target))
		}
		fmt.Fprintln(w)
		for _, s := range p.Steps {
			mark := " "
			if s.Destructive {
				mark = "!"
			}
			fmt.Fprintf(w, "  %s %-*s  %s\n", mark, tw, s.Target, s.Action)
			if s.Detail != "" {
				fmt.Fprintf(w, "%s\n", wrap(s.Detail, "    "+strings.Repeat(" ", tw+2), 76))
			}
		}
	}
	if len(p.Warnings) > 0 {
		fmt.Fprintln(w)
		for _, s := range p.Warnings {
			fmt.Fprintf(w, "%s\n", wrap("Note: "+s, "  ", 76))
		}
	}
	if len(p.Blockers) > 0 {
		fmt.Fprintf(w, "\n  This can't go ahead yet:\n")
		for _, s := range p.Blockers {
			fmt.Fprintf(w, "%s\n", wrap("- "+s, "    ", 76))
		}
	}
	fmt.Fprintln(w)
}

// wrap breaks s into lines of at most width columns, each starting with
// prefix. Existing line breaks are kept. A paragraph that starts with "- "
// gets a hanging indent.
func wrap(s, prefix string, width int) string {
	var out []string
	for _, para := range strings.Split(s, "\n") {
		cont := prefix
		if strings.HasPrefix(para, "- ") {
			cont = prefix + "  "
		}
		line, lead := prefix, prefix
		for _, word := range strings.Fields(para) {
			if len(line) > len(lead) && len(line)+1+len(word) > width {
				out = append(out, line)
				line, lead = cont, cont
			}
			if len(line) > len(lead) {
				line += " "
			}
			line += word
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func triWord(t state.Tri, yes, no string) string {
	switch t {
	case state.Yes:
		return yes
	case state.No:
		return no
	}
	return "unknown"
}

// printCluster: nodes, then one row per host.
func printCluster(w io.Writer, snap state.ClusterSnapshot) {
	switch snap.Transport {
	case state.TransportAPI:
		fmt.Fprintf(w, "\n  Read through the Proxmox API, with the read-only token.\n")
	case state.TransportSSH:
		fmt.Fprintf(w, "\n  Read over SSH, with pvesh on the entry node.\n")
	}
	if snap.TransportNote != "" {
		fmt.Fprintf(w, "%s\n", wrap(snap.TransportNote, "  ", 76))
	}
	fmt.Fprintf(w, "\n  Nodes:")
	for _, n := range snap.Nodes {
		s := "online"
		if !n.Online {
			s = "OFFLINE"
		}
		e := ""
		if n.Entry {
			e = ", entry"
		}
		fmt.Fprintf(w, "  %s (%s%s)", n.Name, s, e)
	}
	fmt.Fprintf(w, "\n\n    %-12s %-10s %-10s %-14s %s\n", "Host", "Container", "Node", "State", "NAS")
	for _, h := range snap.Hosts {
		var nas []string
		for _, m := range h.Mounts {
			nas = append(nas, m.App+" "+triWord(m.Attached, "attached", "NOT ATTACHED"))
		}
		switch {
		case h.Conflict != "":
			fmt.Fprintf(w, "    %-12s %s\n", h.Name, h.Conflict)
		case !h.Deployed:
			fmt.Fprintf(w, "    %-12s %-10s %-10s %-14s\n", h.Name, "-", "-", "not deployed")
		default:
			fmt.Fprintf(w, "    %-12s %-10s %-10s %-14s %s\n", h.Name, h.VMID, h.Node, h.Status, strings.Join(nas, ", "))
		}
	}
	fmt.Fprintln(w)
}

func unitWord(u state.UnitState) string {
	switch u {
	case state.UnitMissing:
		return "missing"
	case state.UnitStale:
		return "outdated"
	case state.UnitCurrent:
		return "current"
	}
	return "unknown"
}

// printNAS: the exports, then one row per app and node.
func printNAS(w io.Writer, snap state.NASSnapshot) {
	if !snap.Configured {
		fmt.Fprintf(w, "\n%s\n\n", wrap(snap.ExportsNote, "  ", 76))
		return
	}
	fmt.Fprintf(w, "\n  NAS %s, NFS options %s\n\n", snap.Server, snap.Options)
	fmt.Fprintf(w, "    %-12s %-36s %-9s %s\n", "App", "Export", "Path", "On the NAS")
	for _, a := range snap.Apps {
		kind := "default"
		if a.Custom {
			kind = "custom"
		}
		fmt.Fprintf(w, "    %-12s %-36s %-9s %s\n", a.Name, a.Export, kind, triWord(a.Exported, "exported", "NOT EXPORTED"))
	}
	if snap.ExportsNote != "" {
		fmt.Fprintf(w, "%s\n", wrap(snap.ExportsNote, "    ", 76))
	}
	fmt.Fprintf(w, "\n    %-12s %-8s %-9s %-26s %s\n", "App", "Node", "Unit", "Mounted", "Marker")
	var problems []string
	for _, a := range snap.Apps {
		for _, ns := range a.Nodes {
			if !ns.Checked {
				what := "not checked"
				if ns.NeedsLogin {
					what = "needs a login"
				}
				fmt.Fprintf(w, "    %-12s %-8s %s\n", a.Name, ns.Node, what)
			} else {
				mounted := "no"
				switch {
				case ns.Mounted && ns.SourceMatches:
					mounted = "yes"
				case ns.Mounted:
					mounted = "WRONG SOURCE"
				}
				marker := "-"
				if ns.Mounted {
					marker = triWord(ns.Marker, "yes", "MISSING")
				}
				fmt.Fprintf(w, "    %-12s %-8s %-9s %-26s %s\n", a.Name, ns.Node, unitWord(ns.Unit), mounted, marker)
			}
			if ns.Problem != "" && !contains(problems, ns.Problem) {
				problems = append(problems, ns.Problem)
			}
		}
	}
	for _, n := range snap.Nodes {
		if !n.Online {
			problems = append(problems, n.Name+" is offline, so it wasn't checked.")
		}
	}
	if len(problems) > 0 {
		fmt.Fprintln(w)
		for _, p := range problems {
			fmt.Fprintf(w, "%s\n", wrap("- "+p, "    ", 76))
		}
	}
	fmt.Fprintln(w)
}
