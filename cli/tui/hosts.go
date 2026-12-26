package tui

import (
	"context"
	"fmt"
	"sort"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/KleinDev0/NixOS/cli/state"
)

// cell is a status for one table cell: a level and a few words.
type cell struct {
	l    level
	text string
}

func (m *model) cellStr(c cell) string { return m.th.mark(c.l, c.text, m.frame) }

func (m *model) hostState(name string) *state.HostState {
	if !m.clusterSrc.have {
		return nil
	}
	for i := range m.cluster.Hosts {
		if m.cluster.Hosts[i].Name == name {
			return &m.cluster.Hosts[i]
		}
	}
	return nil
}

// clusterPending says how the cluster stands when there is no snapshot.
func (m *model) clusterPending() cell {
	switch {
	case !m.configured():
		return cell{lvUnknown, "no settings"}
	case m.clusterSrc.loading:
		return cell{lvBusy, "reading"}
	case m.clusterSrc.login != nil:
		return cell{lvWarn, "login needed"}
	case m.clusterSrc.err != nil:
		return cell{lvUnknown, "unknown"}
	}
	return cell{lvUnknown, "not checked"}
}

func (m *model) containerCell(h state.HostSpec) cell {
	hs := m.hostState(h.Name)
	if hs == nil {
		if m.clusterSrc.login != nil {
			return cell{lvUnknown, "not read"}
		}
		return m.clusterPending()
	}
	switch {
	case hs.Conflict != "":
		return cell{lvBad, "conflict"}
	case !hs.Deployed:
		return cell{lvWarn, "not deployed"}
	case hs.Status == "running" && len(m.waiting(h)) > 0:
		return cell{lvWarn, "update waiting"}
	case hs.Status == "running":
		return cell{lvGood, "running"}
	case hs.Status == "":
		return cell{lvUnknown, "state unknown"}
	}
	return cell{lvWarn, hs.Status}
}

// offlineText follows the name of a host without internet.
const offlineText = "is only on the certificate network, so it can't join the tailnet."

func (m *model) tailnetCell(h state.HostSpec) cell {
	if h.Offline {
		return cell{lvUnknown, "off"}
	}
	hs := m.hostState(h.Name)
	if hs == nil {
		return cell{lvUnknown, "not checked"}
	}
	if !hs.Deployed || hs.Conflict != "" {
		if !h.Tailnet {
			return cell{lvUnknown, "off"}
		}
		return cell{lvUnknown, ""}
	}
	if hs.Status != "running" {
		return cell{lvUnknown, hs.Status}
	}
	e := m.tailnet[h.Name]
	if e == nil {
		return cell{lvUnknown, "not checked"}
	}
	if e.src.loading && !e.src.have {
		return cell{lvBusy, "checking"}
	}
	if e.src.login != nil {
		return cell{lvWarn, "login needed"}
	}
	if e.src.err != nil {
		return cell{lvUnknown, "could not check"}
	}
	switch e.st.Joined {
	case state.Yes:
		return cell{lvGood, "joined"}
	case state.No:
		if !h.Tailnet {
			return cell{lvUnknown, "off"}
		}
		return cell{lvBad, "not joined"}
	}
	return cell{lvUnknown, "unknown"}
}

func (m *model) nasCell(h state.HostSpec) cell {
	if len(h.NAS) == 0 {
		return cell{lvUnknown, "none"}
	}
	hs := m.hostState(h.Name)
	total := len(h.NAS)
	if hs == nil {
		if c := m.clusterPending(); c.l == lvBusy {
			return c
		}
		return cell{lvUnknown, fmt.Sprintf("%d needed", total)}
	}
	if !hs.Deployed || hs.Conflict != "" {
		return cell{lvUnknown, fmt.Sprintf("%d needed", total)}
	}
	yes, no := 0, 0
	for _, mt := range hs.Mounts {
		switch mt.Attached {
		case state.Yes:
			yes++
		case state.No:
			no++
		}
	}
	switch {
	case no > 0:
		return cell{lvBad, fmt.Sprintf("%d of %d", yes, total)}
	case yes == total:
		return cell{lvGood, fmt.Sprintf("%d of %d", yes, total)}
	}
	return cell{lvUnknown, fmt.Sprintf("%d of %d", yes, total)}
}

func fieldLevel(s state.FieldState) level {
	switch s {
	case state.FieldOK:
		return lvGood
	case state.FieldMissing:
		return lvBad
	case state.FieldPlaceholder, state.FieldNotHidden, state.FieldUnknown:
		return lvWarn
	}
	return lvUnknown
}

func (m *model) itemsFor(host string) []*state.ItemAudit {
	var out []*state.ItemAudit
	for i := range m.items {
		it := &m.items[i]
		if it.Common {
			out = append(out, it)
			continue
		}
		for _, u := range it.UsedBy {
			if u == host {
				out = append(out, it)
				break
			}
		}
	}
	return out
}

func (m *model) secretsCell(h state.HostSpec) cell {
	items := m.itemsFor(h.Name)
	if len(items) == 0 {
		return cell{lvUnknown, "none"}
	}
	if !m.audit.have {
		if m.audit.loading {
			return cell{lvBusy, "checking"}
		}
		return cell{lvUnknown, "not checked"}
	}
	ok, total := 0, 0
	l := lvGood
	for _, it := range items {
		for _, f := range it.Fields {
			total++
			fl := fieldLevel(f.State)
			if fl == lvGood {
				ok++
			}
			l = worst(l, fl)
		}
		if it.State == state.ItemIssues || it.State == state.ItemDuplicate {
			l = worst(l, lvWarn)
		}
	}
	return cell{l, fmt.Sprintf("%d of %d OK", ok, total)}
}

func (m *model) hostLevel(h state.HostSpec) level {
	c := m.containerCell(h)
	if c.l == lvBusy || c.l == lvUnknown {
		return c.l
	}
	if c.text == "not deployed" {
		return lvWarn
	}
	ls := []level{c.l}
	for _, x := range []cell{m.tailnetCell(h), m.nasCell(h), m.secretsCell(h)} {
		if x.l != lvUnknown && x.l != lvBusy {
			ls = append(ls, x.l)
		}
	}
	return worst(ls...)
}

// --- the tab --------------------------------------------------------------------

type hostsTab struct {
	cur      int
	off      int
	detail   int // detail pane scroll
	selected map[string]bool
}

func (t *hostsTab) host(m *model) (state.HostSpec, bool) {
	if t.cur < 0 || t.cur >= len(m.inv.Hosts) {
		return state.HostSpec{}, false
	}
	return m.inv.Hosts[t.cur], true
}

func (t *hostsTab) selectedNames() []string {
	var out []string
	for n, ok := range t.selected {
		if ok {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

func (m *model) nodesStrip(w int) []string {
	th := m.th
	label := th.bold.Render("Nodes ")
	if !m.clusterSrc.have {
		c := m.clusterPending()
		text := map[string]string{
			"no settings":  "not read: no settings yet. Fill them in on the Settings tab.",
			"reading":      "reading the cluster.",
			"login needed": "",
			"unknown":      "could not be read.",
			"not checked":  "not read yet.",
		}[c.text]
		if m.clusterSrc.login != nil {
			return wrapIndent(label+th.glyph(lvWarn, 0)+" ", th.warn.Render(m.clusterSrc.login.Reason+" Press c to log in."), w)
		}
		return []string{th.trunc(label+th.mark(c.l, text, m.frame), w)}
	}
	var parts []string
	for _, n := range m.cluster.Nodes {
		switch {
		case !n.Online:
			parts = append(parts, th.mark(lvBad, n.Name+" offline", 0))
		case n.Entry:
			parts = append(parts, th.mark(lvGood, n.Name+" (entry)", 0))
		default:
			parts = append(parts, th.mark(lvGood, n.Name, 0))
		}
	}
	s := label + strings.Join(parts, "   ")
	if m.clusterSrc.loading {
		s += "   " + th.mark(lvBusy, "reading again", m.frame)
	}
	if b := m.transportBadge(); b != "" {
		if pad := w - width(s) - width(b) - 3; pad >= 0 {
			s += strings.Repeat(" ", pad+3) + th.dim.Render(b)
		} else {
			return append([]string{th.trunc(s, w)}, th.trunc(th.dim.Render("Cluster "+b+"."), w))
		}
	}
	return []string{th.trunc(s, w)}
}

func (t *hostsTab) view(m *model, w, h int) []string {
	th := m.th
	var out []string
	if m.invErr != nil {
		return wrapIndent(th.glyph(lvBad, 0)+" ", "The repo could not be read: "+errText(m.invErr), w)
	}
	out = append(out, m.nodesStrip(w)...)
	// A banner for a cluster problem, kept above the table, and what is
	// worth knowing about how it was read.
	switch {
	case m.clusterSrc.err != nil && !m.clusterSrc.loading && m.clusterSrc.login == nil:
		out = append(out, m.clusterErrorLines(w)...)
	case m.clusterSrc.have && m.clusterNote != "":
		out = append(out, wrapIndent(th.glyph(lvUnknown, 0)+" ", th.dim.Render(m.clusterNote), w)...)
	}
	out = append(out, "")
	sel := len(t.selectedNames()) > 0
	cols := []column{}
	if sel {
		cols = append(cols, column{title: "", min: 3, max: 3})
	}
	cols = append(cols,
		column{title: "Host", min: 6, max: 18, flex: true},
		column{title: "Container", min: 9, max: 18, flex: true},
		column{title: "VMID", min: 4, max: 7},
		column{title: "Node", min: 4, max: 10, flex: true},
		column{title: "Tailnet", min: 9, max: 16, flex: true},
		column{title: "NAS mounts", min: 6, max: 12, flex: true},
		column{title: "Secrets", min: 9, max: 14, flex: true},
	)
	var rows [][]string
	for i, hs := range m.inv.Hosts {
		var r []string
		if sel {
			if t.selected[hs.Name] {
				r = append(r, th.accent.Render("[x]"))
			} else {
				r = append(r, "[ ]")
			}
		}
		name := hs.Name
		if i == t.cur {
			name = th.sel.Render(name)
		}
		vmid, node := "", ""
		if st := m.hostState(hs.Name); st != nil && st.Deployed {
			vmid, node = st.VMID, st.Node
			if st.Conflict != "" {
				vmid, node = "", ""
			}
		}
		r = append(r,
			th.glyph(m.hostLevel(hs), m.frame)+" "+name,
			m.cellStr(m.containerCell(hs)),
			vmid, node,
			m.cellStr(m.tailnetCell(hs)),
			m.cellStr(m.nasCell(hs)),
			m.cellStr(m.secretsCell(hs)),
		)
		rows = append(rows, r)
	}
	if len(rows) == 0 {
		out = append(out, th.mark(lvUnknown, "The repo defines no deployable hosts.", 0))
		return out
	}
	hs, _ := t.host(m)
	return m.master(out, cols, rows, t.cur, &t.off, func(dw, _ int) []string { return t.detailLines(m, hs, dw) }, &t.detail, w, h)
}

// scrollDetail clips detail lines to h, starting at *off, and says when
// more is hidden.
func scrollDetail(th theme, lines []string, off *int, h int) []string {
	if h <= 0 {
		return nil
	}
	if len(lines) <= h {
		*off = 0
		return lines
	}
	if *off > len(lines)-h+1 {
		*off = len(lines) - h + 1
	}
	if *off < 0 {
		*off = 0
	}
	vis := append([]string(nil), lines[*off:*off+h-1]...)
	rest := len(lines) - *off - (h - 1)
	// Short enough for the narrowest panel, 44 cells.
	more := fmt.Sprintf("%d more %s: ", rest, plural(rest, "line", "lines"))
	switch {
	case rest > 0 && *off > 0:
		more += th.scrollKeys() + " or [ ] scrolls"
	case rest > 0:
		more += "shift+" + th.arrowDown() + " or ] scrolls down"
	default:
		more = "shift+" + th.arrowUp() + " or [ scrolls back up"
	}
	return append(vis, th.dim.Render(more))
}

// kv renders a label and a value with the label in a fixed-width column.
func (m *model) kv(label string, value string, w int) []string {
	lw := 11
	return wrapIndent(m.th.dim.Render(m.th.fit(label, lw)), value, w)
}

func (t *hostsTab) detailLines(m *model, h state.HostSpec, w int) []string {
	th := m.th
	var l []string
	l = append(l, th.title.Render(h.Name))
	hs := m.hostState(h.Name)
	cc := m.containerCell(h)
	switch {
	case hs == nil:
		l = append(l, m.kv("Container", m.cellStr(cc), w)...)
	case hs.Conflict != "":
		l = append(l, m.kv("Container", th.mark(lvBad, hs.Conflict, 0), w)...)
		l = append(l, m.kv("", "Remove or rename the others in Proxmox.", w)...)
	case !hs.Deployed:
		l = append(l, m.kv("Container", th.mark(lvWarn, "Not deployed. Press d to deploy it.", 0), w)...)
	default:
		l = append(l, m.kv("Container", th.mark(cc.l, fmt.Sprintf("%s on %s, %s", hs.VMID, hs.Node, hs.Status), 0), w)...)
	}
	cores := "cores"
	if h.Cores == "1" {
		cores = "core"
	}
	l = append(l, m.kv("Size", fmt.Sprintf("%s %s, %s MiB memory, %s GiB disk on %s", dash(h.Cores), cores, dash(h.Memory), dash(h.Disk), dash(h.Storage)), w)...)
	if h.Template != "" {
		l = append(l, m.kv("Template", h.Template, w)...)
	}
	tc := m.tailnetCell(h)
	tl := m.cellStr(tc)
	if e := m.tailnet[h.Name]; e != nil {
		switch {
		case e.src.login != nil:
			tl = th.mark(lvWarn, e.src.login.Reason+" Press c to log in.", 0)
		case e.src.err != nil:
			tl = th.mark(lvUnknown, "Could not check: "+errText(e.src.err), 0)
		case e.st.Joined == state.Yes && e.st.Name != "":
			s := "Joined as " + strings.TrimSuffix(e.st.Name, ".") + "."
			if first, _, _ := strings.Cut(e.st.Name, "."); h.Tailnet && first != h.TailnetName && len(m.waiting(h)) == 0 {
				s += " Should be " + h.TailnetName + ": the name may be taken, or set by hand on Headscale."
			}
			if !h.Tailnet {
				s += " Set to stay off, but joined until it is logged out."
			}
			tl = th.mark(lvGood, s, 0)
		case !h.Tailnet:
			tl = th.mark(lvUnknown, tailnetOff(h), 0)
		case e.st.Joined == state.No:
			s := "Not joined. Press j to join it."
			if e.st.State != "" {
				s = "Not joined (tailscale says " + e.st.State + "). Press j to join it."
			}
			tl = th.mark(lvBad, s, 0)
		}
	} else if hs != nil && hs.Deployed && hs.Status != "running" {
		tl = th.mark(lvUnknown, "Not checked: the container is not running.", 0)
	} else if hs != nil && !hs.Deployed {
		tl = th.mark(lvUnknown, "Joins when deployed.", 0)
		if !h.Tailnet {
			tl = th.mark(lvUnknown, tailnetOff(h), 0)
		}
	}
	if h.Offline {
		tl = th.mark(lvUnknown, "Off: it "+offlineText, 0)
	}
	l = append(l, m.kv("Tailnet", tl, w)...)
	l = append(l, m.serviceLines(h, w)...)

	l = append(l, "")
	if len(h.NAS) == 0 {
		l = append(l, th.dim.Render("No NAS mounts."))
	} else {
		l = append(l, th.bold.Render("NAS mounts"))
		for _, u := range h.NAS {
			att := state.Unknown
			if hs != nil {
				for _, mt := range hs.Mounts {
					if mt.App == u.App {
						att = mt.Attached
					}
				}
			}
			mode := "read and write"
			if u.ReadOnly {
				mode = "read only"
			}
			desc := fmt.Sprintf("%s at %s (%s)", u.App, u.Path, mode)
			var c cell
			switch {
			case att == state.Yes:
				c = cell{lvGood, desc + ": attached."}
			case att == state.No:
				c = cell{lvBad, desc + ": not on the container yet. Press u to add it."}
			case hs != nil && !hs.Deployed:
				c = cell{lvUnknown, desc + ": attached when deployed."}
			default:
				c = cell{lvUnknown, desc + ": not known."}
			}
			l = append(l, wrapIndent("  "+th.glyph(c.l, m.frame)+" ", c.text, w)...)
		}
	}

	l = append(l, "")
	items := m.itemsFor(h.Name)
	if len(items) == 0 {
		l = append(l, th.dim.Render("No secrets."))
	} else {
		head := "Secrets"
		if !m.audit.have {
			head += th.dim.Render(" (not checked yet: press 2, then c)")
		}
		l = append(l, th.bold.Render("Secrets")+strings.TrimPrefix(head, "Secrets"))
		for _, it := range items {
			c := m.itemCell(it)
			name := it.Item
			if it.Common {
				name += th.dim.Render(" (every host)")
			}
			l = append(l, wrapIndent("  "+th.glyph(c.l, m.frame)+" ", name+": "+c.text, w)...)
		}
	}
	return l
}

// tailnetOff: what it means that a host is left out.
func tailnetOff(h state.HostSpec) string {
	s := "Off. Press t to include it."
	if h.TailnetOnly {
		s += " Its service only listens on the tailnet, so it is unreachable."
	}
	return s
}

func dash(s string) string {
	if s == "" {
		return "?"
	}
	return s
}

func (t *hostsTab) hints(m *model) []hint {
	h, ok := t.host(m)
	var hs []hint
	hs = append(hs, hint{m.th.arrows(), "move"})
	if !ok {
		return hs
	}
	st := m.hostState(h.Name)
	if m.clusterSrc.login != nil {
		hs = append(hs, hint{"c", "log in to " + nodeLabel(m.clusterSrc.login.Node)})
	} else if e := m.tailnet[h.Name]; e != nil && e.src.login != nil {
		hs = append(hs, hint{"c", "log in to " + nodeLabel(e.src.login.Node)})
	}
	if st != nil && !st.Deployed && st.Conflict == "" {
		if t.selected[h.Name] {
			hs = append(hs, hint{"space", "unselect"})
		} else {
			hs = append(hs, hint{"space", "select"})
		}
	}
	if n := len(t.selectedNames()); n > 0 {
		hs = append(hs, hint{"d", fmt.Sprintf("deploy %d selected", n)})
	} else if st != nil && st.Conflict == "" && !st.Deployed {
		hs = append(hs, hint{"d", "deploy"})
	}
	if st != nil && st.Deployed && st.Conflict == "" {
		if len(m.waiting(h)) > 0 {
			hs = append(hs, hint{"u", m.th.warn.Bold(true).Render("update now")})
		} else {
			hs = append(hs, hint{"u", "update"})
		}
		hs = append(hs, hint{"s", "send secrets again"})
		if e := m.tailnet[h.Name]; e != nil && e.st.Joined == state.Yes && h.Tailnet {
			hs = append(hs, hint{"j", "re-join the tailnet"})
		} else if h.Tailnet {
			hs = append(hs, hint{"j", "join the tailnet"})
		}
	}
	if !h.Offline {
		hs = append(hs, hint{"e", "name and port 80"})
		if h.Tailnet {
			hs = append(hs, hint{"t", "leave out of the tailnet"})
		} else {
			hs = append(hs, hint{"t", "include in the tailnet"})
		}
	}
	hs = append(hs, hint{"r", "refresh"})
	return hs
}

func (t *hostsTab) key(m *model, k tea.KeyPressMsg) tea.Cmd {
	n := len(m.inv.Hosts)
	if t.selected == nil {
		t.selected = map[string]bool{}
	}
	switch k.String() {
	case "up":
		if t.cur > 0 {
			t.cur--
			t.detail = 0
		}
		return nil
	case "down":
		if t.cur < n-1 {
			t.cur++
			t.detail = 0
		}
		return nil
	case "home":
		t.cur, t.detail = 0, 0
		return nil
	case "end":
		t.cur, t.detail = max(0, n-1), 0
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
		if m.clusterSrc.login != nil {
			return m.connect(m.clusterSrc.login.Node)
		}
		if h, ok := t.host(m); ok {
			if e := m.tailnet[h.Name]; e != nil && e.src.login != nil {
				return m.connect(e.src.login.Node)
			}
		}
		if !m.clusterSrc.have && m.configured() && !m.clusterSrc.loading {
			return m.connect("")
		}
		return nil
	}
	h, ok := t.host(m)
	if !ok {
		return nil
	}
	st := m.hostState(h.Name)
	switch k.String() {
	case "space":
		if st == nil {
			m.setFlash(lvUnknown, "The cluster has not been read yet.")
			return nil
		}
		if st.Deployed || st.Conflict != "" {
			m.setFlash(lvUnknown, h.Name+" is already deployed. Press u to update it.")
			return nil
		}
		t.selected[h.Name] = !t.selected[h.Name]
		if t.cur < n-1 {
			t.cur++
		}
		return nil
	case "esc":
		if len(t.selectedNames()) > 0 {
			t.selected = map[string]bool{}
			m.setFlash(lvUnknown, "Selection cleared.")
		}
		return nil
	case "d":
		if m.refuseWhileRunning() {
			return nil
		}
		hosts := t.selectedNames()
		if len(hosts) == 0 {
			if st == nil {
				m.setFlash(lvUnknown, "Wait until the cluster has been read.")
				return nil
			}
			hosts = []string{h.Name}
		}
		needNode := false
		for _, name := range hosts {
			if s := m.hostState(name); s != nil && !s.Deployed {
				needNode = true
			}
		}
		build := func(m *model, node string) tea.Cmd {
			b := m.b
			title := "Working out what deploying " + strings.Join(hosts, ", ") + " would do."
			t.selected = map[string]bool{}
			return m.startPlan(title, func(ctx context.Context) (state.Plan, error) {
				return b.PlanDeploy(ctx, hosts, node)
			})
		}
		if !needNode {
			node := ""
			if st != nil && len(hosts) == 1 {
				node = st.Node
			}
			return build(m, node)
		}
		intro := fmt.Sprintf("Which node should %s run on?", strings.Join(hosts, ", "))
		m.pushModal(newNodeModal(intro, m.cluster.Nodes, build))
		return nil
	case "s":
		if st == nil || !st.Deployed || st.Conflict != "" {
			m.setFlash(lvUnknown, "Secrets can only be sent to a deployed container.")
			return nil
		}
		b, name := m.b, h.Name
		return m.startPlan("Working out what sending the secrets to "+name+" again would do.", func(ctx context.Context) (state.Plan, error) {
			return b.PlanRotate(ctx, name)
		})
	case "u":
		if st == nil || !st.Deployed || st.Conflict != "" {
			m.setFlash(lvUnknown, "Only a deployed container can be updated. Press d to deploy this one.")
			return nil
		}
		return m.planUpdate(h.Name)
	case "t":
		if m.refuseWhileRunning() {
			return nil
		}
		if h.Offline {
			m.setFlash(lvUnknown, h.Name+" "+offlineText)
			return nil
		}
		s := hostSettings(h)
		s.Tailnet = !s.Tailnet
		return m.saveHost(h, s, false, nil)
	case "e", "enter":
		if m.refuseWhileRunning() {
			return nil
		}
		if h.Offline {
			m.setFlash(lvUnknown, h.Name+" "+offlineText)
			return nil
		}
		m.pushModal(newHostModal(h))
		return nil
	case "j":
		if h.Offline {
			m.setFlash(lvUnknown, h.Name+" "+offlineText)
			return nil
		}
		if !h.Tailnet {
			m.setFlash(lvUnknown, h.Name+" is left out of the tailnet. Press t to include it first.")
			return nil
		}
		if st == nil || !st.Deployed || st.Conflict != "" {
			m.setFlash(lvUnknown, "Only a deployed container can join the tailnet.")
			return nil
		}
		force := false
		if e := m.tailnet[h.Name]; e != nil && e.st.Joined == state.Yes {
			force = true
		}
		b, name := m.b, h.Name
		return m.startPlan("Working out what joining "+name+" to the tailnet would do.", func(ctx context.Context) (state.Plan, error) {
			return b.PlanJoin(ctx, name, force)
		})
	}
	return nil
}

// badge of a tab: its name, the worst level, and a long and a short text.
func (m *model) badge(t Tab) (string, level, string, string) {
	switch t {
	case TabHosts:
		return m.hostsBadge()
	case TabSecrets:
		return m.secretsBadge()
	case TabNAS:
		return m.nasBadge()
	case TabCerts:
		return m.certsBadge()
	}
	return m.settingsBadge()
}

func (m *model) hostsBadge() (string, level, string, string) {
	if !m.clusterSrc.have {
		c := m.clusterPending()
		return "Hosts", c.l, c.text, ""
	}
	bad, warn, undeployed := 0, 0, 0
	for _, h := range m.inv.Hosts {
		if m.containerCell(h).text == "not deployed" {
			undeployed++
			continue
		}
		switch m.hostLevel(h) {
		case lvBad:
			bad++
		case lvWarn:
			warn++
		}
	}
	var parts []string
	if bad > 0 {
		parts = append(parts, fmt.Sprintf("%d with problems", bad))
	}
	if warn > 0 {
		parts = append(parts, fmt.Sprintf("%d %s attention", warn, plural(warn, "needs", "need")))
	}
	if undeployed > 0 {
		parts = append(parts, fmt.Sprintf("%d not deployed", undeployed))
	}
	switch {
	case bad > 0:
		return "Hosts", lvBad, strings.Join(parts, ", "), itoa(bad + warn + undeployed)
	case len(parts) > 0:
		return "Hosts", lvWarn, strings.Join(parts, ", "), itoa(warn + undeployed)
	}
	return "Hosts", lvGood, fmt.Sprintf("all %d running", len(m.inv.Hosts)), ""
}
