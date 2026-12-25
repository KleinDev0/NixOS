package tui

// The Hosts tab's view of what runs in a container (its open ports), and
// the box that changes a host's tailnet name and what port 80 leads to.

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/KleinDev0/NixOS/cli/state"
)

type servicesEntry struct {
	src source
	hs  state.HostServices
}

type servicesMsg struct {
	gen  int
	host string
	hs   state.HostServices
	err  error
}

// loadServices reads the open ports of every running container.
func (m *model) loadServices() tea.Cmd {
	var cmds []tea.Cmd
	for _, h := range m.cluster.Hosts {
		if !h.Deployed || h.Conflict != "" || h.Status != "running" {
			delete(m.services, h.Name)
			continue
		}
		e := m.services[h.Name]
		if e == nil {
			e = &servicesEntry{}
			m.services[h.Name] = e
		}
		gen, name, b, ctx := e.src.start(), h.Name, m.b, m.ctx
		cmds = append(cmds, func() tea.Msg {
			hs, err := b.Services(ctx, name)
			return servicesMsg{gen: gen, host: name, hs: hs, err: err}
		})
	}
	return tea.Batch(cmds...)
}

// waiting: what the config file says that the running container doesn't have
// yet, in words. Empty when there is nothing to update, or it isn't known.
func (m *model) waiting(h state.HostSpec) []string {
	e := m.services[h.Name]
	if e == nil || !e.src.have {
		return nil
	}
	if !e.hs.Recorded {
		return []string{"it was set up before nixlxc recorded its settings"}
	}
	var out []string
	if h.Tailnet && h.TailnetName != e.hs.TailnetName {
		out = append(out, "the tailnet name "+h.TailnetName)
	}
	if h.WebPort != e.hs.WebPort {
		if h.WebPort == "" {
			out = append(out, "port 80 leading nowhere")
		} else {
			out = append(out, "port 80 leading to "+h.WebPort)
		}
	}
	return out
}

func portName(p state.OpenPort) string {
	switch {
	case p.What != "" && p.Process != "":
		return p.What + " (" + p.Process + ")"
	case p.Process != "":
		return p.Process
	}
	return "unknown process"
}

// webTarget: what listens on the port that port 80 leads to.
func webTarget(hs state.HostServices, port string) (state.OpenPort, bool) {
	n, _ := strconv.Atoi(port)
	for _, p := range hs.Ports {
		if p.Proto == "tcp" && p.Port == n {
			return p, true
		}
	}
	return state.OpenPort{}, false
}

// serviceLines: the settings and the open ports, for the details.
func (m *model) serviceLines(h state.HostSpec, w int) []string {
	th := m.th
	var l []string
	e := m.services[h.Name]
	have := e != nil && e.src.have
	if h.Tailnet {
		t := "leads nowhere. Press e to choose the port it opens."
		lv := lvUnknown
		if h.WebPort != "" {
			t, lv = "leads to port "+h.WebPort, lvGood
			if have {
				p, ok := webTarget(e.hs, h.WebPort)
				switch {
				case !ok:
					t, lv = t+", but nothing listens there.", lvWarn
				case p.Reach == state.ReachInside:
					t, lv = t+", but "+portName(p)+" only listens inside the container.", lvWarn
				default:
					t += ", " + portName(p) + "."
				}
			}
		}
		l = append(l, m.kv("Port 80", th.mark(lv, t, 0), w)...)
	}
	if ws := m.waiting(h); len(ws) > 0 {
		l = append(l, m.kv("Waiting", th.warn.Render(th.mark(lvWarn, "Not on the container yet: "+strings.Join(ws, ", ")+". Press u to update it.", 0)), w)...)
	}
	if e == nil {
		return l
	}
	l = append(l, "")
	switch {
	case e.src.loading && !have:
		return append(l, th.mark(lvBusy, "Reading the open ports.", m.frame))
	case e.src.err != nil && !have:
		return append(l, wrapIndent(th.glyph(lvUnknown, 0)+" ", "The open ports could not be read: "+errText(e.src.err), w)...)
	case !have:
		return l[:len(l)-1]
	}
	l = append(l, th.bold.Render("Open ports"))
	for _, p := range e.hs.Ports {
		lv, reach := lvGood, "tailnet"
		switch {
		case p.Reach == state.ReachInside:
			lv, reach = lvUnknown, "inside only"
		case p.Reach == state.ReachEverywhere && h.Tailnet:
			reach = "tailnet and LAN"
		case p.Reach == state.ReachEverywhere:
			reach = "LAN"
		case !h.Tailnet:
			lv, reach = lvUnknown, "tailnet only, which is off"
		}
		num := fmt.Sprintf("%d/%s", p.Port, p.Proto)
		l = append(l, wrapIndent("  "+th.glyph(lv, 0)+" "+th.fit(num, 10)+" ", portName(p)+th.dim.Render("  "+reach), w)...)
	}
	return l
}

// --- changing a host's settings ----------------------------------------------------

type hostSavedMsg struct {
	host  string
	from  *hostModal // nil: the t key
	saved state.HostSaved
	errs  []state.FieldError
	err   error
}

func hostSettings(h state.HostSpec) state.HostSettings {
	return state.HostSettings{Tailnet: h.Tailnet, TailnetName: h.TailnetName, WebPort: h.WebPort}
}

func (m *model) saveHost(h state.HostSpec, s state.HostSettings, push bool, from *hostModal) tea.Cmd {
	b, ctx := m.b, m.ctx
	return func() tea.Msg {
		saved, errs, err := b.SaveHost(ctx, h.Name, s, push)
		return hostSavedMsg{host: h.Name, from: from, saved: saved, errs: errs, err: err}
	}
}

// hostModal edits the tailnet name and the port behind port 80.
type hostModal struct {
	h      state.HostSpec
	in     [2]lineInput
	push   bool
	focus  int // 0 and 1: the inputs, 2: push
	saving bool
	errs   []string
}

func newHostModal(h state.HostSpec) *hostModal {
	hm := &hostModal{h: h}
	hm.in[0].paste(h.TailnetName)
	hm.in[1].paste(h.WebPort)
	return hm
}

func (hm *hostModal) animating() bool { return hm.saving }

func (hm *hostModal) paste(s string) {
	if !hm.saving && hm.focus < 2 {
		hm.in[hm.focus].paste(strings.TrimSpace(s))
	}
}

func (hm *hostModal) key(m *model, k tea.KeyPressMsg) (bool, tea.Cmd) {
	if hm.saving {
		return false, nil
	}
	switch k.String() {
	case "esc":
		m.setFlash(lvUnknown, "Not changed.")
		return true, nil
	case "tab", "down":
		hm.focus = (hm.focus + 1) % 3
		return false, nil
	case "shift+tab", "up":
		hm.focus = (hm.focus + 2) % 3
		return false, nil
	case "enter":
		hm.saving, hm.errs = true, nil
		s := hostSettings(hm.h)
		s.TailnetName, s.WebPort = strings.TrimSpace(hm.in[0].value()), strings.TrimSpace(hm.in[1].value())
		return false, m.saveHost(hm.h, s, hm.push, hm)
	}
	hm.errs = nil
	if hm.focus == 2 {
		if k.String() == "space" {
			hm.push = !hm.push
		}
		return false, nil
	}
	hm.in[hm.focus].key(k)
	return false, nil
}

func (hm *hostModal) view(m *model, w int) (string, []string, []hint) {
	th := m.th
	lw := 24
	row := func(i int, label, value string) string {
		mark := "  "
		if hm.focus == i && !hm.saving {
			mark = th.cursorMark() + " "
		}
		return mark + th.fit(th.bold.Render(label), lw) + value
	}
	push := "no"
	if hm.push {
		push = "yes"
	}
	l := []string{
		row(0, "Name on the tailnet", hm.in[0].view(th, hm.focus == 0 && !hm.saving, w-lw-2)),
		row(1, "Port 80 leads to port", hm.in[1].view(th, hm.focus == 1 && !hm.saving, w-lw-2)),
		row(2, "Push to GitHub too", push+th.dim.Render("  (space switches)")),
		"",
	}
	if e := m.services[hm.h.Name]; e != nil && e.src.have {
		var ps []string
		for _, p := range e.hs.Ports {
			if p.Proto == "tcp" && p.Reach != state.ReachInside && p.Port != 22 {
				ps = append(ps, fmt.Sprintf("%d %s", p.Port, portName(p)))
			}
		}
		if len(ps) > 0 {
			l = append(l, wrapIndent(th.bold.Render("Listening now: "), strings.Join(ps, ", "), w)...)
			l = append(l, "")
		}
	}
	for _, s := range wrapLines("Saved in hosts/"+hm.h.Name+"/container.conf and committed. The repo is public, so don't use a name that says who you are. The container only changes when you update it.", w) {
		l = append(l, th.dim.Render(s))
	}
	if hm.saving {
		l = append(l, "", th.mark(lvBusy, "Saving.", m.frame))
		return "Settings of " + hm.h.Name, l, nil
	}
	for _, e := range hm.errs {
		l = append(l, wrapIndent(th.glyph(lvBad, 0)+" ", th.bad.Render(e), w)...)
	}
	return "Settings of " + hm.h.Name, l, []hint{{"enter", "save"}, {"tab", "next line"}, {"esc", "cancel"}}
}

// onHostSaved takes over the saved settings and offers the update that puts
// them on the container.
func (m *model) onHostSaved(msg hostSavedMsg) tea.Cmd {
	hm := msg.from
	if hm != nil {
		hm.saving = false
	}
	var errs []string
	for _, e := range msg.errs {
		errs = append(errs, e.Message)
	}
	if msg.err != nil {
		errs = append(errs, "Not saved: "+errText(msg.err))
	}
	if len(errs) > 0 {
		if hm != nil {
			hm.errs = errs
		} else {
			m.setFlash(lvBad, strings.Join(errs, " "))
		}
		return nil
	}
	if hm != nil {
		m.closeModalWhere(func(md modal) bool { return md == modal(hm) })
	}
	inv, err := m.b.Inventory() // local and fast
	if err == nil {
		m.inv = inv
	}
	var h state.HostSpec
	for _, x := range m.inv.Hosts {
		if x.Name == msg.host {
			h = x
		}
	}
	if !msg.saved.Changed && !msg.saved.Pushed && msg.saved.Problem == "" {
		m.setFlash(lvUnknown, "Nothing was changed.")
		return nil
	}
	text := "Saved."
	switch {
	case msg.saved.Pushed && msg.saved.Committed:
		text = "Saved, committed and pushed."
	case msg.saved.Pushed:
		text = "Pushed."
	case msg.saved.Committed:
		text = "Saved and committed."
	}
	lv := lvGood
	if msg.saved.Problem != "" {
		text, lv = strings.TrimPrefix(text+" ", "Saved. ")+msg.saved.Problem, lvWarn
	}
	if hm == nil {
		st := m.hostState(h.Name)
		switch {
		case !h.Tailnet:
			text = h.Name + " is left out of the tailnet from now on. " + text
		case st != nil && st.Deployed:
			text = h.Name + " is included in the tailnet. Press j to join it now. " + text
		default:
			text = h.Name + " is included in the tailnet: it joins when it is deployed. " + text
		}
	}
	m.setFlash(lv, text)
	st := m.hostState(h.Name)
	if hm == nil || st == nil || !st.Deployed || st.Conflict != "" || len(m.waiting(h)) == 0 {
		return nil
	}
	name := h.Name
	m.pushModal(&confirmModal{
		title: "Update " + name + " now?",
		text:  text + "\n\nThe container doesn't have this yet: " + strings.Join(m.waiting(h), ", ") + ". Updating backs it up first and then switches it over. You see the plan before anything happens.",
		yes:   "show the update",
		no:    "later",
		onYes: func(m *model) tea.Cmd { return m.planUpdate(name) },
	})
	return nil
}

func (m *model) planUpdate(name string) tea.Cmd {
	b := m.b
	return m.startPlan("Working out what updating "+name+" would do.", func(ctx context.Context) (state.Plan, error) {
		return b.PlanUpdate(ctx, name)
	})
}
