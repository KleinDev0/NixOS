package tui

import (
	"context"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/KleinDev0/NixOS/cli/state"
)

// nasRow is one expected data source, with whatever is known about it.
type nasRow struct {
	name string
	app  *state.NASApp // nil until the NAS has been read
}

func (m *model) nasRows() []nasRow {
	var rows []nasRow
	byName := map[string]*state.NASApp{}
	if m.nasSrc.have {
		for i := range m.nas.Apps {
			byName[m.nas.Apps[i].Name] = &m.nas.Apps[i]
		}
	}
	seen := map[string]bool{}
	for _, a := range m.inv.NASApps {
		rows = append(rows, nasRow{name: a, app: byName[a]})
		seen[a] = true
	}
	if m.nasSrc.have {
		for i := range m.nas.Apps {
			if !seen[m.nas.Apps[i].Name] {
				rows = append(rows, nasRow{name: m.nas.Apps[i].Name, app: &m.nas.Apps[i]})
			}
		}
	}
	return rows
}

// nasNodes are the column nodes: every node the NAS check knows, or the
// cluster's nodes.
func (m *model) nasNodes() []state.Node {
	if m.nasSrc.have && len(m.nas.Nodes) > 0 {
		return m.nas.Nodes
	}
	return m.cluster.Nodes
}

func nodeState(a *state.NASApp, node string) *state.NASNodeState {
	if a == nil {
		return nil
	}
	for i := range a.Nodes {
		if a.Nodes[i].Node == node {
			return &a.Nodes[i]
		}
	}
	return nil
}

// nodeCell sums up one app on one node: a level, a short word for the
// matrix and a sentence for the details.
func (m *model) nodeCell(a *state.NASApp, n state.Node) (cell, string) {
	if a == nil {
		if m.nasSrc.loading {
			return cell{lvBusy, "checking"}, "Being checked."
		}
		return cell{lvUnknown, "not checked"}, "Not checked yet."
	}
	if !n.Online {
		return cell{lvUnknown, "offline"}, "The node is offline, so it was not checked."
	}
	ns := nodeState(a, n.Name)
	if ns == nil {
		return cell{lvUnknown, "not checked"}, "The node was not checked."
	}
	if !ns.Checked {
		if ns.NeedsLogin {
			return cell{lvWarn, "login"}, "Needs a login before it can be checked. Press c to log in to " + n.Name + "."
		}
		p := ns.Problem
		if p == "" {
			p = "It could not be checked."
		}
		return cell{lvUnknown, "not checked"}, p
	}
	np := "/mnt/nas/" + a.Name
	for _, u := range a.UsedBy {
		if u.NodePath != "" {
			np = u.NodePath
			break
		}
	}
	// The backend's sentence says what is wrong when it has one; ours is
	// the fallback. Either way the second part says what applying does.
	say := func(ours, action string) string {
		s := ours
		if ns.Problem != "" {
			s = ns.Problem
		}
		if action != "" {
			s += " " + action
		}
		return s
	}
	switch {
	case ns.Unit == state.UnitMissing && ns.Mounted:
		return cell{lvBad, "no unit"}, say(np+" is mounted, but not by a mount unit, so it does not come back after a reboot.", "Applying installs the unit.")
	case ns.Unit == state.UnitMissing:
		return cell{lvBad, "no unit"}, say("No mount unit is installed for "+np+".", "Applying installs it.")
	case ns.Unit == state.UnitStale && ns.Mounted:
		return cell{lvWarn, "old unit"}, say("Mounted, but the mount unit was written for other settings than the current ones.", "Applying rewrites it.")
	case ns.Unit == state.UnitStale:
		return cell{lvBad, "old unit"}, say("The mount unit was written for other settings and nothing is mounted.", "Applying rewrites it.")
	case !ns.Mounted:
		return cell{lvBad, "unmounted"}, say("The mount unit is installed but "+np+" is not mounted.", "Applying mounts it.")
	case !ns.SourceMatches:
		src := ns.Source
		if src == "" {
			src = "something else"
		}
		return cell{lvWarn, "wrong source"}, say("Mounted from "+src+", which is not the export the settings name ("+a.Export+").", "Applying remounts it.")
	case ns.Marker == state.No:
		return cell{lvWarn, "no marker"}, say("Mounted, but the .nas marker is not at its root, so containers will refuse to use it.", "Applying creates the marker.")
	case ns.Marker == state.Unknown:
		return cell{lvWarn, "marker?"}, say("Mounted, but whether the .nas marker is there could not be told.", "")
	}
	return cell{lvGood, "mounted"}, say("Mounted at "+np+" from "+ns.Source+", with its marker.", "")
}

func (m *model) exportCell(a *state.NASApp) (cell, string) {
	if a == nil {
		if m.nasSrc.loading {
			return cell{lvBusy, "checking"}, "Being checked."
		}
		return cell{lvUnknown, "not checked"}, "Not checked yet."
	}
	switch a.Exported {
	case state.Yes:
		return cell{lvGood, "exported"}, "The NAS exports " + a.Export + "."
	case state.No:
		return cell{lvBad, "not exported"}, "The NAS does not list " + a.Export + " as an export. Create the dataset and share it over NFS on the NAS, or change the path with e."
	}
	why := m.nas.ExportsNote
	if why == "" {
		why = "Whether the NAS exports it could not be told."
	}
	return cell{lvUnknown, "unknown"}, why
}

// usersCells: one entry per host that uses the app, with whether its
// container has it attached.
func (m *model) appUsers(r nasRow) []state.NASUse {
	if r.app != nil && len(r.app.UsedBy) > 0 {
		return r.app.UsedBy
	}
	var out []state.NASUse
	for _, h := range m.inv.Hosts {
		for _, u := range h.NAS {
			if u.App == r.name {
				out = append(out, u)
			}
		}
	}
	return out
}

func (m *model) attachCell(u state.NASUse) (cell, string) {
	hs := m.hostState(u.Host)
	if hs == nil {
		c := m.clusterPending()
		return cell{c.l, u.Host}, u.Host + ": the cluster has not been read."
	}
	if hs.Conflict != "" {
		return cell{lvBad, u.Host}, u.Host + ": several containers have this name."
	}
	if !hs.Deployed {
		return cell{lvUnknown, u.Host}, u.Host + ": not deployed yet, so nothing to attach to."
	}
	for _, mt := range hs.Mounts {
		if mt.App != u.App {
			continue
		}
		mode := "read and write"
		if u.ReadOnly {
			mode = "read only"
		}
		switch mt.Attached {
		case state.Yes:
			return cell{lvGood, u.Host}, fmt.Sprintf("%s: the container has it at %s (%s).", u.Host, u.Path, mode)
		case state.No:
			return cell{lvBad, u.Host}, fmt.Sprintf("%s: the container does not have the mount point %s. Deploying %s again adds it.", u.Host, u.Path, u.Host)
		}
	}
	return cell{lvUnknown, u.Host}, u.Host + ": not known."
}

func (m *model) nasRowLevel(r nasRow) level {
	if r.app == nil {
		if m.nasSrc.loading {
			return lvBusy
		}
		return lvUnknown
	}
	ec, _ := m.exportCell(r.app)
	ls := []level{ec.l}
	for _, n := range m.nasNodes() {
		c, _ := m.nodeCell(r.app, n)
		if c.l != lvUnknown {
			ls = append(ls, c.l)
		}
	}
	for _, u := range m.appUsers(r) {
		c, _ := m.attachCell(u)
		if c.l != lvUnknown && c.l != lvBusy {
			ls = append(ls, c.l)
		}
	}
	return worst(ls...)
}

type nasTab struct {
	cur    int
	off    int
	detail int
}

func (t *nasTab) view(m *model, w, h int) []string {
	th := m.th
	var out []string
	switch {
	case !m.configured():
		out = append(out, wrapIndent(th.glyph(lvUnknown, 0)+" ", "Not checked: there are no settings yet. Fill in the NAS address on the Settings tab.", w)...)
	case m.nasSrc.loading && !m.nasSrc.have:
		out = append(out, th.mark(lvBusy, "Checking the NAS and every node. This only reads.", m.frame))
	case m.nasSrc.login != nil && !m.nasSrc.loading:
		out = append(out, wrapIndent(th.glyph(lvWarn, 0)+" ", th.warn.Render(m.nasSrc.login.Reason+" Press c to log in."), w)...)
	case m.nasSrc.err != nil:
		s := "The NAS check failed: " + errText(m.nasSrc.err) + " Press r to try again."
		out = append(out, wrapIndent(th.glyph(lvBad, 0)+" ", th.bad.Render(s), w)...)
	case m.nasSrc.have && !m.nas.Configured:
		out = append(out, wrapIndent(th.glyph(lvWarn, 0)+" ", th.warn.Render("No NAS address or base path is set. Set them on the Settings tab."), w)...)
	case m.nasSrc.have:
		s := th.bold.Render("NAS ") + m.nas.Server
		if m.nas.ExportsNote != "" {
			s += "   " + th.mark(lvUnknown, m.nas.ExportsNote, 0)
		}
		if m.nasSrc.loading {
			s += "   " + th.mark(lvBusy, "checking again", m.frame)
		}
		out = append(out, th.trunc(s, w))
	}
	// Nodes that need a login, said in place.
	var logins []string
	for _, n := range m.nasLoginNodes() {
		logins = append(logins, n)
	}
	if len(logins) > 0 {
		out = append(out, th.trunc(th.mark(lvWarn, strings.Join(logins, ", ")+": login needed, press c.", 0), w))
	}
	out = append(out, "")

	rows := m.nasRows()
	if len(rows) == 0 {
		out = append(out, th.mark(lvUnknown, "No host in the repo mounts anything from the NAS.", 0))
		return out
	}
	if t.cur >= len(rows) {
		t.cur = len(rows) - 1
	}
	nodes := m.nasNodes()
	cols := []column{
		{title: "Data source", min: 8, max: 16, flex: true},
		{title: "Export on the NAS", min: 8, max: 30, flex: true},
		{title: "NAS", min: 3, max: 14},
	}
	for _, n := range nodes {
		cols = append(cols, column{title: n.Name, min: width(n.Name), max: 14})
	}
	cols = append(cols, column{title: "Containers", min: 10, max: 40, flex: true})
	build := func(words bool) [][]string {
		var trs [][]string
		for i, r := range rows {
			name := r.name
			if i == t.cur {
				name = th.sel.Render(name)
			}
			exp := ""
			if r.app != nil {
				exp = r.app.Export
			}
			ec, _ := m.exportCell(r.app)
			ecs := th.glyph(ec.l, m.frame)
			if words {
				ecs = m.cellStr(ec)
			}
			row := []string{th.glyph(m.nasRowLevel(r), m.frame) + " " + name, exp, ecs}
			for _, n := range nodes {
				c, _ := m.nodeCell(r.app, n)
				if words {
					row = append(row, m.cellStr(c))
				} else {
					row = append(row, th.glyph(c.l, m.frame))
				}
			}
			var us []string
			for _, u := range m.appUsers(r) {
				c, _ := m.attachCell(u)
				us = append(us, m.cellStr(c))
			}
			row = append(row, strings.Join(us, "  "))
			trs = append(trs, row)
		}
		return trs
	}
	// Node cells carry a word when there is room, with the details beside
	// the table if that fits too, under it otherwise. Without room for
	// words, the cells show only the symbol.
	trs := build(true)
	nat := tableWidth(cols, trs)
	beside := false
	switch {
	case w >= 120 && nat <= w-47:
		beside = true
	case nat <= w:
	default:
		trs = build(false)
		beside = w >= 120 && tableWidth(cols, trs) <= w-47
	}
	r := rows[t.cur]
	return m.masterLayout(out, cols, trs, t.cur, &t.off, func(dw int) []string { return t.detailLines(m, r, dw) }, &t.detail, w, h, beside)
}

func (m *model) nasLoginNodes() []string {
	var out []string
	seen := map[string]bool{}
	if !m.nasSrc.have {
		return nil
	}
	for _, a := range m.nas.Apps {
		for _, ns := range a.Nodes {
			if ns.NeedsLogin && !seen[ns.Node] {
				seen[ns.Node] = true
				out = append(out, ns.Node)
			}
		}
	}
	return out
}

func (t *nasTab) detailLines(m *model, r nasRow, w int) []string {
	th := m.th
	var l []string
	l = append(l, th.title.Render(r.name))
	users := m.appUsers(r)
	lw := width("On the NAS")
	for _, n := range m.nasNodes() {
		lw = max(lw, width("On "+n.Name))
	}
	for _, u := range users {
		lw = max(lw, width("In "+u.Host))
	}
	lw += 2
	line := func(label string, c cell, text string) {
		l = append(l, wrapIndent(th.fit(th.dim.Render(label), lw)+th.glyph(c.l, m.frame)+" ", text, w)...)
	}
	ec, es := m.exportCell(r.app)
	if r.app != nil && r.app.Custom {
		es += " This is a custom path from the settings."
	}
	line("On the NAS", ec, es)
	for _, n := range m.nasNodes() {
		c, s := m.nodeCell(r.app, n)
		line("On "+n.Name, c, s)
	}
	if len(users) == 0 {
		l = append(l, th.dim.Render("No host uses it."))
	}
	for _, u := range users {
		c, s := m.attachCell(u)
		line("In "+u.Host, c, upperFirst(strings.TrimPrefix(s, u.Host+": ")))
	}
	return l
}

func (t *nasTab) hints(m *model) []hint {
	hs := []hint{{m.th.arrows(), "move"}}
	if m.nasSrc.login != nil {
		hs = append(hs, hint{"c", "log in to " + nodeLabel(m.nasSrc.login.Node)})
	} else if ln := m.nasLoginNodes(); len(ln) > 0 {
		hs = append(hs, hint{"c", "log in to " + ln[0]})
	}
	if m.configured() {
		hs = append(hs, hint{"a", "repair this one"}, hint{"A", "repair all"}, hint{"e", "change its export path"})
	}
	hs = append(hs, hint{"r", "refresh"})
	return hs
}

func (t *nasTab) key(m *model, k tea.KeyPressMsg) tea.Cmd {
	rows := m.nasRows()
	switch k.String() {
	case "up":
		if t.cur > 0 {
			t.cur--
			t.detail = 0
		}
		return nil
	case "down":
		if t.cur < len(rows)-1 {
			t.cur++
			t.detail = 0
		}
		return nil
	case "home":
		t.cur, t.detail = 0, 0
		return nil
	case "end":
		t.cur, t.detail = max(0, len(rows)-1), 0
		return nil
	case "pgdown":
		t.detail += 5
		return nil
	case "pgup":
		t.detail = max(0, t.detail-5)
		return nil
	case "r":
		return m.refreshAll(true)
	case "c":
		if m.nasSrc.login != nil {
			return m.connect(m.nasSrc.login.Node)
		}
		if ln := m.nasLoginNodes(); len(ln) > 0 {
			return m.connect(ln[0])
		}
		return nil
	}
	if !m.configured() {
		m.setFlash(lvUnknown, "There are no settings yet. Fill them in on the Settings tab first.")
		return nil
	}
	switch k.String() {
	case "a", "A":
		var apps []string
		what := "every app"
		if k.String() == "a" && t.cur < len(rows) {
			apps = []string{rows[t.cur].name}
			what = rows[t.cur].name
		}
		b := m.b
		return m.startPlan("Working out what installing or repairing the mounts for "+what+" would do.", func(ctx context.Context) (state.Plan, error) {
			return b.PlanNAS(ctx, apps)
		})
	case "e":
		if t.cur >= len(rows) {
			return nil
		}
		app := rows[t.cur].name
		cur := m.settings.NASPaths[app]
		def := strings.TrimRight(m.settings.NASExportBase, "/") + "/" + app
		im := &inputModal{
			title: "Export path for " + app,
			intro: "The path on the NAS that " + app + " is exported from. The default is " + def + ".",
			help:  "This only changes your local settings. The nodes are not touched until you apply it with a, and you see the plan first.",
			field: state.FieldNASPathPrefix + app,
			in:    lineInput{buf: []rune(cur)},
			tag:   "nas:" + app,
		}
		im.save = func(m *model, v string) tea.Cmd {
			s := cloneSettings(m.settings)
			if v == "" || v == def {
				delete(s.NASPaths, app)
			} else {
				s.NASPaths[app] = v
			}
			return m.saveSettings(s, im.tag)
		}
		m.pushModal(im)
		return nil
	}
	return nil
}

func cloneSettings(s state.Settings) state.Settings {
	c := s
	c.NASPaths = map[string]string{}
	for k, v := range s.NASPaths {
		c.NASPaths[k] = v
	}
	c.StaleOverrides = append([]string(nil), s.StaleOverrides...)
	return c
}

func (m *model) nasBadge() (string, level, string, string) {
	if !m.configured() {
		return "NAS", lvUnknown, "no settings", ""
	}
	if !m.nasSrc.have {
		if m.nasSrc.loading {
			return "NAS", lvBusy, "checking", ""
		}
		if m.nasSrc.login != nil {
			return "NAS", lvWarn, "login needed", "!"
		}
		if m.nasSrc.err != nil {
			return "NAS", lvBad, "check failed", "!"
		}
		return "NAS", lvUnknown, "not checked", ""
	}
	bad, warn := 0, 0
	rows := m.nasRows()
	for _, r := range rows {
		switch m.nasRowLevel(r) {
		case lvBad:
			bad++
		case lvWarn:
			warn++
		}
	}
	switch {
	case bad > 0 && warn > 0:
		return "NAS", lvBad, fmt.Sprintf("%d broken, %d %s attention", bad, warn, plural(warn, "needs", "need")), itoa(bad + warn)
	case bad > 0:
		return "NAS", lvBad, fmt.Sprintf("%d broken", bad), itoa(bad)
	case warn > 0:
		return "NAS", lvWarn, fmt.Sprintf("%d %s attention", warn, plural(warn, "needs", "need")), itoa(warn)
	}
	return "NAS", lvGood, fmt.Sprintf("all %d mounted", len(rows)), ""
}
