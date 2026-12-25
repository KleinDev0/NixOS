package main

// NAS: every app's NFS export, mounted on every Proxmox node at
// /mnt/nas/<app> by a systemd mount unit, with a .nas marker at the root of
// the export (see modules/nas.nix and docs/deploy.md).
//
// Every script here is generated with shq-quoted values and run with
// `bash -s` (script on stdin). What comes back is a strict, line-based,
// tab-separated format that is parsed and validated, never evaluated.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KleinDev0/NixOS/cli/state"
)

const (
	nasProbeHeader = "nixlxc-nas-probe 1"
	nasNetdevOpt   = "_netdev"
	nasCmdTimeout  = "10" // seconds, for anything that touches the NFS mount
)

// nasExpect: what the settings say one app's mount should be.
type nasExpect struct {
	App   string
	Where string // /mnt/nas/<app>
	What  string // server:/export ("" when the NAS isn't configured)
	Opts  string // the unit's Options= line
}

func nasExpectFor(cfg *Config, app string) nasExpect {
	e := nasExpect{App: app, Where: nasRoot + "/" + app, Opts: cfg.NFSOptions + "," + nasNetdevOpt}
	if p, _ := cfg.NASExport(app); p != "" && cfg.NASServer != "" {
		e.What = cfg.NASServer + ":" + p
	}
	return e
}

// --- the read-only probe ------------------------------------------------------

// nasProbeScript: for each app, the installed unit's What=/Options=, whether
// the path is a mountpoint, what is mounted there and whether the marker is
// visible. Changes nothing. Every access to the mount has a timeout, since a
// hard NFS mount of an unreachable NAS blocks.
func nasProbeScript(apps []string) string {
	q := make([]string, len(apps))
	for i, a := range apps {
		q[i] = shq(a)
	}
	return fmt.Sprintf("set -u\nroot=%s\nmarker=%s\nt=%s\napps=(%s)\n", shq(nasRoot), shq(nasMarker), nasCmdTimeout, strings.Join(q, " ")) + `echo 'nixlxc-nas-probe 1'
clean() { tr -cd '[:print:]' | head -c 400; }
for app in "${apps[@]}"; do
  where="$root/$app"
  unit=$(systemd-escape -p --suffix=mount "$where" 2>/dev/null) || unit=
  f="/etc/systemd/system/$unit"
  u=missing what= opts=
  if [[ -n $unit && -f $f ]]; then
    u=present
    what=$(sed -n 's/^What=//p' "$f" | head -n 1 | clean)
    opts=$(sed -n 's/^Options=//p' "$f" | head -n 1 | clean)
  fi
  mp=0 fstype= src= mk=na
  timeout -k 2 "$t" mountpoint -q "$where" 2>/dev/null
  rc=$?
  if [[ $rc == 0 ]]; then
    mp=1
    fstype=$(findmnt -n -r -o FSTYPE --mountpoint "$where" 2>/dev/null | tail -n 1 | clean)
    src=$(findmnt -n -r -o SOURCE --mountpoint "$where" 2>/dev/null | tail -n 1 | clean)
    timeout -k 2 "$t" test -e "$where/$marker"
    case $? in 0) mk=yes ;; 1) mk=no ;; *) mk=unknown ;; esac
  elif [[ $rc == 124 || $rc == 137 ]]; then
    mp=timeout
  fi
  printf 'app\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$app" "$u" "$what" "$opts" "$mp" "$fstype" "$src" "$mk"
done
echo end
`
}

// probeRow: one app's line from the probe, validated.
type probeRow struct {
	App    string
	Unit   bool // a unit file is installed
	What   string
	Opts   string
	Mount  string // "0", "1" or "timeout"
	FSType string
	Source string
	Marker string // yes, no, na, unknown
}

// parseNASProbe reads the probe's output. Anything unexpected (a missing or
// extra app, an unknown value, a truncated reply) is an error: nothing in it
// is trusted beyond the fixed format.
func parseNASProbe(out []byte, apps []string) (map[string]probeRow, error) {
	want := map[string]bool{}
	for _, a := range apps {
		want[a] = true
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) < 2 || lines[0] != nasProbeHeader || lines[len(lines)-1] != "end" {
		return nil, errors.New("the reply was incomplete or not in the expected format")
	}
	rows := map[string]probeRow{}
	for _, l := range lines[1 : len(lines)-1] {
		f := strings.Split(l, "\t")
		if len(f) != 9 || f[0] != "app" {
			return nil, errors.New("a line of the reply was not in the expected format")
		}
		r := probeRow{App: f[1], What: f[3], Opts: f[4], Mount: f[5], FSType: f[6], Source: f[7], Marker: f[8]}
		if !want[r.App] {
			return nil, fmt.Errorf("the reply named an app that wasn't asked about: %q", printable(r.App))
		}
		if _, dup := rows[r.App]; dup {
			return nil, fmt.Errorf("the reply named %s twice", r.App)
		}
		switch f[2] {
		case "present":
			r.Unit = true
		case "missing":
		default:
			return nil, errors.New("the reply had an unknown unit state")
		}
		if !oneOf(r.Mount, "0", "1", "timeout") || !oneOf(r.Marker, "yes", "no", "na", "unknown") {
			return nil, errors.New("the reply had an unknown mount or marker state")
		}
		for _, v := range []string{r.What, r.Opts, r.FSType, r.Source} {
			if len(v) > 400 || printable(v) != v {
				return nil, errors.New("the reply had an overlong or unprintable value")
			}
		}
		rows[r.App] = r
	}
	for a := range want {
		if _, ok := rows[a]; !ok {
			return nil, fmt.Errorf("the reply said nothing about %s", a)
		}
	}
	return rows, nil
}

func oneOf(s string, set ...string) bool {
	for _, x := range set {
		if s == x {
			return true
		}
	}
	return false
}

func isNFS(fstype string) bool { return fstype == "nfs" || fstype == "nfs4" }

// unitState compares an installed unit with the settings.
func unitState(r probeRow, e nasExpect) state.UnitState {
	switch {
	case !r.Unit:
		return state.UnitMissing
	case e.What != "" && (r.What != e.What || r.Opts != e.Opts):
		return state.UnitStale
	}
	return state.UnitCurrent
}

// nasNodeState: one app on one node, from its probe row.
func nasNodeState(node string, r probeRow, e nasExpect) state.NASNodeState {
	s := state.NASNodeState{Node: node, Checked: true, Unit: unitState(r, e), Mounted: r.Mount == "1", Source: r.Source}
	if s.Mounted {
		s.SourceMatches = isNFS(r.FSType) && (e.What == "" || r.Source == e.What)
		switch r.Marker {
		case "yes":
			s.Marker = state.Yes
		case "no":
			s.Marker = state.No
		}
	}
	switch {
	case r.Mount == "timeout":
		s.Problem = fmt.Sprintf("%s on %s didn't answer within %s seconds. The NAS may be unreachable.", e.Where, node, nasCmdTimeout)
	case s.Unit == state.UnitMissing && !s.Mounted:
		s.Problem = fmt.Sprintf("There is no mount unit for %s on %s yet.", e.Where, node)
	case !s.Mounted:
		s.Problem = fmt.Sprintf("%s is not mounted on %s.", e.Where, node)
	case !isNFS(r.FSType):
		s.Problem = fmt.Sprintf("%s on %s is a %s mount, not NFS.", e.Where, node, orUnknown(r.FSType))
	case !s.SourceMatches:
		s.Problem = fmt.Sprintf("%s has %s mounted at %s, not %s.", node, orUnknown(r.Source), e.Where, e.What)
	case s.Unit == state.UnitStale:
		s.Problem = fmt.Sprintf("The mount unit for %s on %s was written for other settings than the current ones.", e.Where, node)
	case s.Unit == state.UnitMissing:
		s.Problem = fmt.Sprintf("%s is mounted on %s, but not by a mount unit, so it won't come back after a reboot.", e.Where, node)
	case s.Marker == state.No:
		s.Problem = fmt.Sprintf("The %s marker is missing at the root of %s.", nasMarker, e.What)
	case s.Marker == state.Unknown:
		s.Problem = fmt.Sprintf("Whether the %s marker exists in %s couldn't be checked in time.", nasMarker, e.Where)
	}
	return s
}

func orUnknown(s string) string {
	if s == "" {
		return "an unknown"
	}
	return s
}

// probeNode runs the probe for apps on one node.
func probeNode(ctx context.Context, cl *Cluster, node string, apps []string) (map[string]probeRow, error) {
	var out, errb bytes.Buffer
	err := cl.run(node, "bash -s", cmdOpts{ctx: ctx, stdin: strings.NewReader(nasProbeScript(apps)), stdout: &out, stderr: &errb})
	if err != nil {
		return nil, err
	}
	rows, perr := parseNASProbe(out.Bytes(), apps)
	if perr != nil {
		return nil, fmt.Errorf("%s answered the NAS check in a way nixlxc doesn't understand: %v", node, perr)
	}
	return rows, nil
}

// --- the export list ---------------------------------------------------------

// nasExports asks the NAS for its export list (showmount -e) from the entry
// node. ok false: the list couldn't be read, and note says why.
func nasExports(ctx context.Context, cl *Cluster, server string) (exports map[string]bool, note string) {
	if !validNASServer(server) {
		return nil, "The NAS address in the settings isn't valid, so the export list wasn't read."
	}
	var out bytes.Buffer
	cmd := shjoin("timeout", "-k", "2", nasCmdTimeout, "showmount", "-e", server)
	err := cl.run("", cmd, cmdOpts{ctx: ctx, stdout: &out, stderr: io.Discard})
	var ee *exec.ExitError
	switch {
	case err == nil:
		return parseShowmount(out.Bytes()), ""
	case errors.As(err, &ee) && ee.ExitCode() == 127:
		return nil, fmt.Sprintf("showmount isn't installed on %s, so the NAS's export list couldn't be read. It comes with the nfs-common package (apt install nfs-common).", cl.nodeLabel(""))
	case errors.As(err, &ee) && (ee.ExitCode() == 124 || ee.ExitCode() == 137):
		return nil, "The NAS didn't answer the export list query within " + nasCmdTimeout + " seconds."
	}
	return nil, "The NAS didn't answer the export list query (showmount -e). Some NFS servers don't answer it, so this doesn't mean the exports are missing; the mounts themselves show whether they work."
}

// parseShowmount: the export paths in `showmount -e` output. The header and
// anything that isn't a plain absolute path are ignored.
func parseShowmount(out []byte) map[string]bool {
	m := map[string]bool{}
	for _, l := range strings.Split(string(out), "\n") {
		f := strings.Fields(l)
		if len(f) == 0 || !validNASExport(f[0]) {
			continue
		}
		m[strings.TrimRight(f[0], "/")] = true
	}
	return m
}

// --- the snapshot -------------------------------------------------------------

func (b *backend) NAS(ctx context.Context) (state.NASSnapshot, error) {
	snap := state.NASSnapshot{At: time.Now()}
	inv, err := b.Inventory()
	if err != nil {
		return snap, err
	}
	cfg, _, err := b.config()
	if err != nil {
		return snap, err
	}
	snap.Configured = cfg.hasNAS()
	snap.Server, snap.Options = cfg.NASServer, cfg.NFSOptions
	for _, a := range inv.NASApps {
		app := state.NASApp{Name: a}
		app.Export, app.Custom = cfg.NASExport(a)
		for _, h := range inv.Hosts {
			for _, u := range h.NAS {
				if u.App == a {
					app.UsedBy = append(app.UsedBy, u)
				}
			}
		}
		snap.Apps = append(snap.Apps, app)
	}
	if !snap.Configured {
		snap.ExportsNote = "The NAS address and export base path aren't set yet, so nothing was checked. Set them in Settings."
		return snap, nil
	}
	if len(inv.NASApps) == 0 {
		return snap, nil
	}
	cl, err := b.cluster(ctx)
	if err != nil {
		return snap, err
	}
	nodes, err := cl.nodesCtx(ctx)
	if err != nil {
		return snap, err
	}
	snap.Nodes = stateNodes(nodes, cl.entry())

	type result struct {
		rows map[string]probeRow
		err  error
	}
	var online []string
	for _, n := range nodes {
		if n.Online {
			online = append(online, n.Name)
		}
	}
	results := make([]result, len(online))
	var wg sync.WaitGroup
	for i, n := range online {
		wg.Add(1)
		go func(i int, n string) {
			defer wg.Done()
			// A bug here must not take the process down past its cleanups
			// (this goroutine is not covered by the UI's panic handler).
			defer func() {
				if r := recover(); r != nil {
					results[i] = result{nil, fmt.Errorf("checking %s failed because of an internal error (%v)", n, r)}
				}
			}()
			rows, err := probeNode(ctx, cl, n, inv.NASApps)
			results[i] = result{rows, err}
		}(i, n)
	}
	var exports map[string]bool
	exports, snap.ExportsNote = nasExports(ctx, cl, cfg.NASServer)
	wg.Wait()
	if ctx.Err() != nil {
		return snap, state.ErrCancelled
	}
	for ai := range snap.Apps {
		app := &snap.Apps[ai]
		e := nasExpectFor(cfg, app.Name)
		if exports != nil {
			app.Exported = triOf(exports[strings.TrimRight(app.Export, "/")])
		}
		for i, n := range online {
			r := results[i]
			if r.err != nil {
				app.Nodes = append(app.Nodes, uncheckedNode(n, r.err))
				continue
			}
			app.Nodes = append(app.Nodes, nasNodeState(n, r.rows[app.Name], e))
		}
	}
	return snap, nil
}

func uncheckedNode(node string, err error) state.NASNodeState {
	s := state.NASNodeState{Node: node}
	var ln *state.LoginNeeded
	if errors.As(err, &ln) {
		s.NeedsLogin = true
		s.Problem = ln.Reason
		return s
	}
	s.Problem = sentence(err.Error())
	return s
}

// --- the plan -----------------------------------------------------------------

type nasAction int

const (
	nasInstall nasAction = iota + 1 // write the unit, start it
	nasReplace                      // rewrite the unit, restart it
	nasMount                        // start the existing unit
	nasRemount                      // restart the existing unit
)

// nasWork: what a NAS plan's Run does.
type nasWork struct {
	order   []string                        // nodes, in snapshot order
	actions map[string]map[string]nasAction // node -> app -> action
	markers []string                        // apps whose marker is created
	checked []string                        // nodes that were checked (marker candidates)
}

// planNAS decides from a snapshot what to do for apps (all when empty).
// It only reads the snapshot; the backend attaches Run.
func planNAS(snap state.NASSnapshot, apps []string) (state.Plan, nasWork, error) {
	w := nasWork{actions: map[string]map[string]nasAction{}}
	p := state.Plan{
		Title: "Set up the NAS mounts",
		Summary: "Writes one systemd mount unit per app to /etc/systemd/system on each online node and mounts it, then creates missing " +
			nasMarker + " markers on the NAS. Nothing that is already right is touched, so it is safe to run again.",
	}
	sel := map[string]bool{}
	for _, a := range apps {
		found := false
		for _, x := range snap.Apps {
			found = found || x.Name == a
		}
		if !found {
			return p, w, fmt.Errorf("no host in the repo mounts a NAS app called %s", printable(a))
		}
		sel[a] = true
	}
	if !snap.Configured {
		p.Blockers = append(p.Blockers, "The NAS address and export base path aren't set. Set them in Settings first.")
		return p, w, nil
	}
	if len(snap.Apps) == 0 {
		p.Summary = "No host in the repo mounts anything from the NAS, so there is nothing to do."
		return p, w, nil
	}
	var online []string
	for _, n := range snap.Nodes {
		if n.Online {
			online = append(online, n.Name)
		} else {
			p.Warnings = append(p.Warnings, fmt.Sprintf("%s is offline, so it is left out. Run this again when it's back.", n.Name))
		}
	}
	if len(online) == 0 {
		p.Blockers = append(p.Blockers, "No node of the cluster is online.")
		return p, w, nil
	}
	skipped := map[string]bool{}
	var used []string
	for _, app := range snap.Apps {
		if len(sel) > 0 && !sel[app.Name] {
			continue
		}
		what := snap.Server + ":" + app.Export
		if app.Exported == state.No {
			p.Warnings = append(p.Warnings, fmt.Sprintf("The NAS doesn't list %s as an NFS export, so mounting it will probably fail. Check the NFS share for it in TrueNAS.", app.Export))
		}
		markerYes, willBeMounted := false, false
		for _, ns := range app.Nodes {
			if !ns.Checked {
				if !skipped[ns.Node] {
					skipped[ns.Node] = true
					if ns.NeedsLogin {
						p.Warnings = append(p.Warnings, fmt.Sprintf("%s is left out because it needs a login first: %s Connect to it, then plan again to include it.", ns.Node, ns.Problem))
					} else {
						p.Warnings = append(p.Warnings, fmt.Sprintf("%s is left out because it couldn't be checked: %s", ns.Node, ns.Problem))
					}
				}
				continue
			}
			if !contains(w.checked, ns.Node) {
				w.checked = append(w.checked, ns.Node)
			}
			if ns.Marker == state.Yes {
				markerYes = true
			}
			where := nasRoot + "/" + app.Name
			var act nasAction
			step := state.PlanStep{Target: ns.Node}
			switch {
			case ns.Unit == state.UnitMissing:
				act = nasInstall
				step.Action = "Install the mount unit for " + app.Name
				step.Detail = fmt.Sprintf("Writes a mount unit so that %s mounts %s at %s at every boot, and mounts it now.", ns.Node, what, where)
				if ns.Mounted {
					step.Detail += fmt.Sprintf(" Something is already mounted there (%s); it is remounted by the unit. That fails while a running container uses it: stop that container first.", orUnknown(ns.Source))
					act = nasReplace
				}
			case ns.Unit == state.UnitStale:
				act = nasReplace
				step.Action = "Replace the mount unit for " + app.Name + " (settings changed) and remount"
				step.Detail = fmt.Sprintf("The unit on %s was written for other settings. It is rewritten to mount %s with options %s,%s.", ns.Node, what, snap.Options, nasNetdevOpt)
				if ns.Mounted {
					step.Detail += " Remounting fails while a running container uses the mount: stop that container first."
				}
			case !ns.Mounted:
				act = nasMount
				step.Action = "Mount " + app.Name
				step.Detail = fmt.Sprintf("Starts the existing mount unit, which mounts %s at %s.", what, where)
			case !ns.SourceMatches:
				act = nasRemount
				step.Action = "Remount " + app.Name + " from the right export"
				step.Detail = fmt.Sprintf("%s has %s mounted at %s instead of %s. The mount is restarted from its unit. That fails while a running container uses it: stop that container first.", ns.Node, orUnknown(ns.Source), where, what)
			}
			if act == 0 {
				willBeMounted = true
				continue
			}
			willBeMounted = true
			if w.actions[ns.Node] == nil {
				w.actions[ns.Node] = map[string]nasAction{}
				w.order = append(w.order, ns.Node)
			}
			w.actions[ns.Node][app.Name] = act
			p.Steps = append(p.Steps, step)
		}
		used = append(used, app.Name)
		if !markerYes && willBeMounted {
			w.markers = append(w.markers, app.Name)
			p.Steps = append(p.Steps, state.PlanStep{
				Target: app.Name,
				Action: "Create the " + nasMarker + " marker",
				Detail: fmt.Sprintf("Creates %s at the root of %s, through a node's NFS mount. First it checks on that node that %s really is an NFS mount of that export, so the marker can never end up in a node's local folder.",
					nasMarker, what, nasRoot+"/"+app.Name),
			})
		}
	}
	// Steps grouped by node, then the markers, in a stable order.
	sort.SliceStable(p.Steps, func(i, j int) bool {
		return stepRank(p.Steps[i], w.order) < stepRank(p.Steps[j], w.order)
	})
	if len(p.Steps) == 0 {
		p.Summary = "Everything is already in place: each app is mounted from the right export on every node that was checked, and its marker exists."
		return p, w, nil
	}
	var nodes []string
	nodes = append(nodes, w.order...)
	if len(nodes) > 0 {
		p.Title = "Set up the NAS mounts on " + strings.Join(nodes, ", ")
	} else {
		p.Title = "Create the NAS " + plural(len(w.markers), "marker", "markers")
		p.Summary = "Every mount is already in place, so only the missing " + nasMarker + " " + plural(len(w.markers), "marker is", "markers are") +
			" created on the NAS. Nothing else is touched, so it is safe to run again."
	}
	return p, w, nil
}

func stepRank(s state.PlanStep, order []string) int {
	for i, n := range order {
		if s.Target == n {
			return i
		}
	}
	return len(order)
}

func (b *backend) PlanNAS(ctx context.Context, apps []string) (state.Plan, error) {
	snap, err := b.NAS(ctx)
	if err != nil {
		return state.Plan{}, err
	}
	p, w, err := planNAS(snap, apps)
	if err != nil || len(p.Blockers) > 0 || len(p.Steps) == 0 {
		return p, err
	}
	p.Run = b.runner(func(ctx context.Context) error { return b.runNAS(ctx, w) })
	return p, nil
}

func (b *backend) runNAS(ctx context.Context, w nasWork) error {
	cfg, _, err := b.config()
	if err != nil {
		return err
	}
	if !cfg.hasNAS() {
		return errors.New("the NAS settings were removed in the meantime, so nothing was changed")
	}
	cl, err := b.cluster(ctx)
	if err != nil {
		return err
	}
	var failed []string
	for _, n := range w.order {
		stepf("Setting up the mounts on %s", n)
		var apps []string
		for a := range w.actions[n] {
			apps = append(apps, a)
		}
		sort.Strings(apps)
		if err := installNASUnits(ctx, cl, cfg, n, w.actions[n]); err != nil {
			if errors.Is(err, state.ErrCancelled) {
				return err
			}
			failed = append(failed, sentence(err.Error()))
			warnf("%s", sentence(err.Error()))
			continue
		}
		rows, err := probeNode(ctx, cl, n, apps)
		if err != nil {
			failed = append(failed, sentence(err.Error()))
			continue
		}
		for _, a := range apps {
			s := nasNodeState(n, rows[a], nasExpectFor(cfg, a))
			if s.Mounted && s.SourceMatches {
				logf("%s is mounted on %s from %s.", a, n, s.Source)
				continue
			}
			msg := fmt.Sprintf("%s Look at the mount on %s for the reason: journalctl -u $(systemd-escape -p --suffix=mount %s/%s)", s.Problem, n, nasRoot, a)
			warnf("%s", msg)
			failed = append(failed, msg)
		}
	}
	for _, a := range w.markers {
		stepf("Creating the %s marker for %s", nasMarker, a)
		node, err := createMarker(ctx, cl, cfg, w.checked, a)
		if errors.Is(err, state.ErrCancelled) {
			return err
		}
		if err != nil {
			warnf("%v", err)
			failed = append(failed, err.Error())
			continue
		}
		e := nasExpectFor(cfg, a)
		logf("Created the %s marker at the root of %s (through %s).", nasMarker, e.What, node)
	}
	if len(failed) > 0 {
		return errors.New(strings.Join(failed, "\n"))
	}
	return nil
}

// --- installing units ------------------------------------------------------------

// nasInstallScript writes and starts the mount units for the given apps on
// one node. Units are written atomically, and a unit whose content changed
// (or that is asked to be remounted) is restarted, which remounts it.
func nasInstallScript(cfg *Config, actions map[string]nasAction) string {
	var apps []string
	for a := range actions {
		apps = append(apps, a)
	}
	sort.Strings(apps)
	q := make([]string, len(apps))
	w := make([]string, len(apps))
	rm := make([]string, len(apps))
	for i, a := range apps {
		q[i] = shq(a)
		w[i] = shq(nasExpectFor(cfg, a).What)
		rm[i] = "0"
		if actions[a] == nasRemount || actions[a] == nasReplace {
			rm[i] = "1"
		}
	}
	head := fmt.Sprintf("set -euo pipefail\nroot=%s\nopts=%s\napps=(%s)\nwhats=(%s)\nremount=(%s)\n",
		shq(nasRoot), shq(cfg.NFSOptions), strings.Join(q, " "), strings.Join(w, " "), strings.Join(rm, " "))
	return head + `command -v mount.nfs >/dev/null || { echo "nixlxc: no-nfs-client"; exit 3; }
install -d -m 0755 "$root"
units=()
changed=()
for i in "${!apps[@]}"; do
  app=${apps[$i]}
  what=${whats[$i]}
  where="$root/$app"
  unit=$(systemd-escape -p --suffix=mount "$where")
  install -d -m 0755 "$where"
  cat >"/etc/systemd/system/$unit.new" <<UNIT
# Managed by nixos-configs (nixlxc nas). Re-run it instead of editing.
[Unit]
Description=NAS dataset $app
Wants=network-online.target
After=network-online.target
# Mount before Proxmox starts guests at boot. Ordering only: if the NAS is
# down, guests still start and the app refuses to run (marker missing).
Before=pve-guests.service

[Mount]
What=$what
Where=$where
Type=nfs
Options=$opts,_netdev
TimeoutSec=30

[Install]
WantedBy=remote-fs.target
UNIT
  # Remember which units changed (e.g. a new NAS address), so a mount that is
  # already up gets remounted with the new settings. A plain start won't.
  if cmp -s "/etc/systemd/system/$unit.new" "/etc/systemd/system/$unit"; then
    rm -f "/etc/systemd/system/$unit.new"
  else
    mv -f "/etc/systemd/system/$unit.new" "/etc/systemd/system/$unit"
    changed+=("$unit")
  fi
  units+=("$unit")
done
systemctl daemon-reload
for i in "${!units[@]}"; do
  unit=${units[$i]}
  systemctl enable "$unit" >/dev/null 2>&1 || true
  if { [[ " ${changed[*]-} " == *" $unit "* ]] || [[ ${remount[$i]} == 1 ]]; } && systemctl is-active --quiet "$unit"; then
    # Unmount + mount with the new unit. Fails if a running container holds it.
    systemctl restart "$unit" >/dev/null 2>&1 || echo "nixlxc: in-use ${apps[$i]}"
  else
    systemctl start "$unit" >/dev/null 2>&1 || true
  fi
done
`
}

func installNASUnits(ctx context.Context, cl *Cluster, cfg *Config, node string, actions map[string]nasAction) error {
	var out bytes.Buffer
	err := cl.run(node, "bash -s", cmdOpts{ctx: ctx, stdin: strings.NewReader(nasInstallScript(cfg, actions)), stdout: &out, stderr: rawOut()})
	for _, l := range strings.Split(out.String(), "\n") {
		if app, ok := strings.CutPrefix(l, "nixlxc: in-use "); ok && actions[app] != 0 {
			warnf("%s's mount on %s has new settings but is still mounted with the old ones, because something uses it. Stop the container that uses it, then run this again.", app, node)
		}
	}
	if strings.Contains(out.String(), "nixlxc: no-nfs-client") {
		return fmt.Errorf("%s has no NFS client. Install it on the node (apt install nfs-common), then run this again", node)
	}
	if err != nil {
		if errors.Is(err, state.ErrCancelled) {
			return err
		}
		return fmt.Errorf("writing the mount units on %s failed: %v", node, err)
	}
	return nil
}

// --- the marker ---------------------------------------------------------------
// The marker exists so an app refuses to start when the NAS is NOT mounted
// and Proxmox bind-mounts the node's empty local folder instead. Creating it
// in that local folder would defeat the guard for good, so the script first
// changes into the mount (which pins it: a mount in use can't go away
// underneath) and then checks that the filesystem it is in really is the
// expected NFS export. Only then does it touch the marker.

// markerScript: create the marker in where, which must be an NFS mount of
// expect. Prints one line: <status>\t<kind>\t<detail>.
func markerScript(where, expect string) string {
	return fmt.Sprintf("set -u\nwhere=%s\nexpect=%s\nmarker=%s\nt=%s\n", shq(where), shq(expect), shq(nasMarker), nasCmdTimeout) + `say() { printf '%s\t%s\t%s\n' "$1" "${2-}" "$(printf '%s' "${3-}" | tr -cd '[:print:]' | head -c 300)"; exit 0; }
cd -- "$where" 2>/dev/null || say refused notmounted
fm() { findmnt -n -r -o "$1" -T . 2>/dev/null | tail -n 1; }
[[ $(fm TARGET) == "$where" ]] || say refused notmounted
fs=$(fm FSTYPE)
case $fs in nfs|nfs4) ;; *) say refused fstype "$fs" ;; esac
src=$(fm SOURCE)
[[ $src == "$expect" ]] || say refused source "$src"
timeout -k 2 "$t" test -e "./$marker" && say exists
err=$(timeout -k 2 "$t" touch -- "./$marker" 2>&1)
rc=$?
if [[ $rc == 0 ]]; then
  timeout -k 2 "$t" test -e "./$marker" && say created
  say invisible
fi
[[ $rc == 124 || $rc == 137 ]] && say timeout
say failed "" "$err"
`
}

type markerResult struct {
	Status string // created, exists, invisible, refused, failed, timeout
	Kind   string // for refused: notmounted, fstype, source
	Detail string
}

func parseMarkerResult(out []byte) (markerResult, error) {
	l := strings.TrimRight(string(out), "\n")
	f := strings.Split(l, "\t")
	if strings.Contains(l, "\n") || len(f) != 3 {
		return markerResult{}, errors.New("the reply was not in the expected format")
	}
	r := markerResult{Status: f[0], Kind: f[1], Detail: printable(f[2])}
	if !oneOf(r.Status, "created", "exists", "invisible", "refused", "failed", "timeout") ||
		(r.Status == "refused" && !oneOf(r.Kind, "notmounted", "fstype", "source")) {
		return markerResult{}, errors.New("the reply had an unknown status")
	}
	return r, nil
}

// markerError turns a failed marker creation into sentences the user can
// act on in TrueNAS. nil when the marker is there.
func markerError(r markerResult, app, node string, e nasExpect) error {
	switch r.Status {
	case "created", "exists":
		return nil
	case "refused":
		switch r.Kind {
		case "notmounted":
			return fmt.Errorf("%s is not mounted on %s, so the marker for %s was not created: it would have landed in the node's local folder, which is exactly what the marker is there to catch. Set up the mount first", e.Where, node, app)
		case "fstype":
			return fmt.Errorf("%s on %s is a %s mount, not NFS, so the marker for %s was not created", e.Where, node, orUnknown(r.Detail), app)
		default:
			return fmt.Errorf("%s has %s mounted at %s, not %s, so the marker for %s was not created. Remount it from the right export first", node, orUnknown(r.Detail), e.Where, e.What, app)
		}
	case "invisible":
		return fmt.Errorf("the marker for %s was created through %s, but it can't be seen there afterwards. That usually means requests from the node aren't mapped to the dataset's owner: check the NFS share's Mapall User and Mapall Group in TrueNAS (see \"NAS storage\" in docs/deploy.md)", app, node)
	case "timeout":
		return fmt.Errorf("the NAS didn't answer within %s seconds while the marker for %s was created through %s. Check that the NAS is reachable, then try again", nasCmdTimeout, app, node)
	}
	return errors.New(classifyMarkerFailure(r.Detail, app, node, e))
}

// classifyMarkerFailure: why touch failed, as sentences.
func classifyMarkerFailure(detail, app, node string, e nasExpect) string {
	export := e.What
	if _, p, ok := strings.Cut(e.What, ":"); ok {
		export = p
	}
	d := strings.ToLower(detail)
	switch {
	case strings.Contains(d, "read-only file system"):
		return fmt.Sprintf("The NAS refused to create the marker for %s because the NFS share for %s is read-only. In TrueNAS, edit that NFS share and turn off Read Only, run this again to create the marker, then turn Read Only back on.", app, export)
	case strings.Contains(d, "permission denied"), strings.Contains(d, "operation not permitted"):
		return fmt.Sprintf("The NAS refused to create the marker for %s: permission denied. The NFS share for %s has to map every request to the user and group that own the dataset (Mapall User and Mapall Group in TrueNAS, see \"NAS storage\" in docs/deploy.md). Make them match the dataset's owner, then run this again.", app, export)
	case strings.Contains(d, "stale file handle"):
		return fmt.Sprintf("The NFS mount of %s on %s is stale: the share changed on the NAS while it was mounted. Remount it (systemctl restart on its mount unit, with the containers that use it stopped), then try again.", export, node)
	case strings.Contains(d, "no space left"), strings.Contains(d, "quota exceeded"):
		return fmt.Sprintf("The NAS refused to create the marker for %s because the dataset is full or over its quota.", app)
	}
	if detail == "" {
		detail = "no reason was given"
	}
	return fmt.Sprintf("Creating the marker for %s through %s failed: %s.", app, node, strings.TrimSuffix(detail, "."))
}

// createMarker creates app's marker through the first of nodes where the app
// is verifiably mounted from the right export. It returns the node used.
func createMarker(ctx context.Context, cl *Cluster, cfg *Config, nodes []string, app string) (string, error) {
	e := nasExpectFor(cfg, app)
	if e.What == "" {
		return "", fmt.Errorf("the NAS isn't configured, so the marker for %s can't be created", app)
	}
	var tried []string
	for _, n := range nodes {
		rows, err := probeNode(ctx, cl, n, []string{app})
		if errors.Is(err, state.ErrCancelled) {
			return "", err
		}
		if err != nil {
			tried = append(tried, sentence(err.Error()))
			continue
		}
		s := nasNodeState(n, rows[app], e)
		if s.Marker == state.Yes {
			return n, nil
		}
		if !s.Mounted || !s.SourceMatches {
			tried = append(tried, s.Problem)
			continue
		}
		var out bytes.Buffer
		if err := cl.run(n, "bash -s", cmdOpts{ctx: ctx, stdin: strings.NewReader(markerScript(e.Where, e.What)), stdout: &out, stderr: io.Discard}); err != nil {
			if errors.Is(err, state.ErrCancelled) {
				return "", err
			}
			return "", fmt.Errorf("creating the marker for %s on %s failed: %v", app, n, err)
		}
		r, err := parseMarkerResult(out.Bytes())
		if err != nil {
			return "", fmt.Errorf("%s answered the marker creation for %s in a way nixlxc doesn't understand: %v", n, app, err)
		}
		return n, markerError(r, app, n, e)
	}
	return "", fmt.Errorf("the marker for %s was not created, because no node has %s mounted from %s. %s", app, e.Where, e.What, strings.Join(tried, " "))
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
