package tui

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/KleinDev0/NixOS/cli/state"
)

func itoa(n int) string { return strconv.Itoa(n) }

type screen int

const (
	screenDashboard screen = iota
	screenReview
	screenRun
)

// source is the loading state of one asynchronous read.
type source struct {
	loading bool
	have    bool // a result has arrived at least once
	err     error
	login   *state.LoginNeeded
	at      time.Time
	gen     int
}

func (s *source) start() int {
	s.loading = true
	s.gen++
	return s.gen
}

func (s *source) finish(gen int, err error) bool {
	if gen != s.gen {
		return false
	}
	s.loading = false
	s.err = err
	s.login = nil
	var ln *state.LoginNeeded
	if errors.As(err, &ln) {
		s.login = ln
	}
	if err == nil {
		s.have = true
		s.at = time.Now()
	}
	return true
}

type tailnetEntry struct {
	src source
	st  state.TailnetState
}

type model struct {
	ctx      context.Context
	b        state.Backend
	opts     Options
	th       theme
	dark     bool
	send     func(tea.Msg)
	frontend state.Frontend
	// execFn starts a command on the real terminal. Tests replace it.
	execFn func(c tea.ExecCommand, fn tea.ExecCallback) tea.Cmd
	noTick bool // tests: no animation ticks

	w, h    int
	frame   int
	ticking bool

	tab    Tab
	screen screen
	modals []modal
	flash  string
	flashL level

	// what the repo and this machine say (read at start, instantly)
	inv      state.Inventory
	invErr   error
	settings state.Settings
	setErr   error
	items    []state.ItemAudit
	itemsErr error

	cluster    state.ClusterSnapshot
	clusterSrc source
	// clusterTransport and clusterNote: how the last cluster read went,
	// kept from a failed read too (the snapshot then has no hosts).
	clusterTransport state.Transport
	clusterNote      string
	nas              state.NASSnapshot
	nasSrc           source
	tailnet          map[string]*tailnetEntry
	services         map[string]*servicesEntry
	audit            source
	connecting       string // node being connected to, "" none; "\x00" entry
	// afterConnect runs once the login in progress succeeds (a plan that
	// needed it is worked out again).
	afterConnect func(*model) tea.Cmd

	hosts   hostsTab
	secrets secretsTab
	nasTab  nasTab
	setTab  settingsTab
	certs   certsTab

	tls    state.TLSSnapshot
	tlsSrc source

	review  *reviewState
	run     *runState
	planGen int
	runSeq  int
	// saving: the fields (vault, item, name) whose values are being saved.
	saving map[[3]string]bool
}

func newModel(ctx context.Context, b state.Backend, opts Options) *model {
	m := &model{
		ctx:      ctx,
		b:        b,
		opts:     opts,
		dark:     true,
		tab:      opts.Tab,
		tailnet:  map[string]*tailnetEntry{},
		services: map[string]*servicesEntry{},
		saving:   map[[3]string]bool{},
		w:        80,
		h:        24,
	}
	m.th = newTheme(opts.ASCII, opts.NoColor, m.dark)
	m.execFn = tea.Exec
	m.send = func(tea.Msg) {}
	// The repo-derived skeleton: local reads, fast, so the first frame is
	// already complete.
	m.inv, m.invErr = b.Inventory()
	m.settings, m.setErr = b.Settings()
	m.items, m.itemsErr = b.SecretsInventory()
	m.setTab.reset(m)
	if m.setErr == nil && !m.settings.Exists {
		m.tab = TabSettings
	}
	return m
}

func (m *model) configured() bool { return m.setErr == nil && m.settings.Exists }

// --- messages ---------------------------------------------------------------

type tickMsg struct{}

type clusterMsg struct {
	gen  int
	snap state.ClusterSnapshot
	err  error
}

type nasMsg struct {
	gen  int
	snap state.NASSnapshot
	err  error
}

type tailnetMsg struct {
	gen  int
	host string
	st   state.TailnetState
	err  error
}

type auditMsg struct {
	gen   int
	items []state.ItemAudit
	err   error
}

type localMsg struct {
	inv      state.Inventory
	invErr   error
	settings state.Settings
	setErr   error
	items    []state.ItemAudit
	itemsErr error
	// thenRemote: read the cluster and the NAS again afterwards, with the
	// settings just read.
	thenRemote bool
}

type connectDoneMsg struct {
	node string
	err  error
}

type flashMsg struct {
	text string
	l    level
}

// --- tea.Model ----------------------------------------------------------------

func (m *model) Init() tea.Cmd {
	cmds := []tea.Cmd{tea.RequestBackgroundColor, m.refreshAll(false)}
	return tea.Batch(cmds...)
}

// refreshAll starts every remote read. local also re-reads the repo and the
// settings file.
func (m *model) refreshAll(local bool) tea.Cmd {
	var cmds []tea.Cmd
	if local {
		cmds = append(cmds, m.loadLocal())
	}
	if m.configured() {
		cmds = append(cmds, m.loadCluster(), m.loadNAS(), m.loadTLS())
	}
	if m.b.Session() != state.NoRole {
		cmds = append(cmds, m.loadAudit())
	}
	cmds = append(cmds, m.startTick())
	return tea.Batch(cmds...)
}

func (m *model) loadLocal() tea.Cmd {
	b := m.b
	return func() tea.Msg {
		var l localMsg
		l.inv, l.invErr = b.Inventory()
		l.settings, l.setErr = b.Settings()
		l.items, l.itemsErr = b.SecretsInventory()
		return l
	}
}

func (m *model) loadCluster() tea.Cmd {
	gen := m.clusterSrc.start()
	b, ctx := m.b, m.ctx
	return func() tea.Msg {
		s, err := b.Cluster(ctx)
		return clusterMsg{gen: gen, snap: s, err: err}
	}
}

func (m *model) loadNAS() tea.Cmd {
	gen := m.nasSrc.start()
	b, ctx := m.b, m.ctx
	return func() tea.Msg {
		s, err := b.NAS(ctx)
		return nasMsg{gen: gen, snap: s, err: err}
	}
}

func (m *model) loadAudit() tea.Cmd {
	gen := m.audit.start()
	b, ctx := m.b, m.ctx
	return func() tea.Msg {
		items, err := b.AuditSecrets(ctx)
		return auditMsg{gen: gen, items: items, err: err}
	}
}

func (m *model) isOffline(host string) bool {
	for _, h := range m.inv.Hosts {
		if h.Name == host {
			return h.Offline
		}
	}
	return false
}

func (m *model) loadTailnets() tea.Cmd {
	var cmds []tea.Cmd
	for _, h := range m.cluster.Hosts {
		if !h.Deployed || h.Conflict != "" || h.Status != "running" || m.isOffline(h.Name) {
			delete(m.tailnet, h.Name)
			continue
		}
		e := m.tailnet[h.Name]
		if e == nil {
			e = &tailnetEntry{}
			m.tailnet[h.Name] = e
		}
		gen := e.src.start()
		name := h.Name
		b, ctx := m.b, m.ctx
		cmds = append(cmds, func() tea.Msg {
			st, err := b.Tailnet(ctx, name)
			return tailnetMsg{gen: gen, host: name, st: st, err: err}
		})
	}
	return tea.Batch(cmds...)
}

func (m *model) busy() bool {
	if m.clusterSrc.loading || m.nasSrc.loading || m.tlsSrc.loading || m.audit.loading || m.connecting != "" {
		return true
	}
	for _, e := range m.tailnet {
		if e.src.loading {
			return true
		}
	}
	for _, e := range m.services {
		if e.src.loading {
			return true
		}
	}
	if len(m.saving) > 0 || m.run != nil && !m.run.finished() {
		return true
	}
	for _, md := range m.modals {
		if a, ok := md.(interface{ animating() bool }); ok && a.animating() {
			return true
		}
	}
	return false
}

func (m *model) startTick() tea.Cmd {
	if m.ticking || m.noTick {
		return nil
	}
	m.ticking = true
	return tea.Tick(100*time.Millisecond, func(time.Time) tea.Msg { return tickMsg{} })
}

func (m *model) setFlash(l level, text string) {
	m.flash, m.flashL = text, l
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	cmd := m.update(msg)
	// Keep the spinner going while anything is in progress.
	if !m.ticking && m.busy() {
		cmd = tea.Batch(cmd, m.startTick())
	}
	return m, cmd
}

func (m *model) update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
		if m.run != nil {
			m.run.resize(m)
		}
		if m.review != nil {
			m.review.resize(m)
		}
		return nil
	case tea.BackgroundColorMsg:
		m.dark = msg.IsDark()
		m.th = newTheme(m.opts.ASCII, m.opts.NoColor, m.dark)
		return nil
	case tickMsg:
		m.ticking = false
		m.frame++
		if m.busy() {
			return m.startTick()
		}
		return nil
	case flashMsg:
		m.setFlash(msg.l, msg.text)
		return nil

	case localMsg:
		m.inv, m.invErr = msg.inv, msg.invErr
		m.settings, m.setErr = msg.settings, msg.setErr
		if m.audit.have && msg.itemsErr == nil {
			// keep the audited items; the inventory only matters before
			// the first audit.
		} else {
			m.items, m.itemsErr = msg.items, msg.itemsErr
		}
		if !m.setTab.dirty {
			m.setTab.reset(m)
		}
		if msg.thenRemote && m.configured() {
			return tea.Batch(m.loadCluster(), m.loadNAS(), m.loadTLS())
		}
		return nil
	case clusterMsg:
		if !m.clusterSrc.finish(msg.gen, msg.err) {
			return nil
		}
		m.clusterTransport, m.clusterNote = msg.snap.Transport, msg.snap.TransportNote
		if msg.err == nil {
			m.cluster = msg.snap
			return tea.Batch(m.loadTailnets(), m.loadServices())
		}
		return nil
	case nasMsg:
		if m.nasSrc.finish(msg.gen, msg.err) && msg.err == nil {
			m.nas = msg.snap
		}
		return nil
	case tlsMsg:
		if m.tlsSrc.finish(msg.gen, msg.err) {
			m.tls = msg.snap // what needs no login is there even with an error
		}
		return nil
	case servicesMsg:
		e := m.services[msg.host]
		if e != nil && e.src.finish(msg.gen, msg.err) && msg.err == nil {
			e.hs = msg.hs
		}
		return nil
	case hostSavedMsg:
		return m.onHostSaved(msg)
	case tailnetMsg:
		e := m.tailnet[msg.host]
		if e != nil && e.src.finish(msg.gen, msg.err) && msg.err == nil {
			e.st = msg.st
		}
		return nil
	case auditMsg:
		if m.audit.finish(msg.gen, msg.err) && msg.err == nil {
			m.items = msg.items
		}
		return nil
	case loggedOutMsg:
		m.audit = source{gen: m.audit.gen + 1}
		if msg.l.itemsErr == nil {
			m.items = msg.l.items
		}
		m.setFlash(lvUnknown, "Logged out of Proton Pass.")
		return nil
	case connectDoneMsg:
		m.connecting = ""
		then := m.afterConnect
		m.afterConnect = nil
		if msg.err != nil && !errors.Is(msg.err, state.ErrCancelled) {
			m.setFlash(lvBad, "Logging in to "+nodeLabel(msg.node)+" failed: "+errText(msg.err))
		} else if msg.err == nil {
			m.setFlash(lvGood, "Logged in to "+nodeLabel(msg.node)+". Reading the cluster and the NAS again.")
		}
		cmd := tea.Batch(m.loadCluster(), m.loadNAS(), m.loadTLS())
		if msg.err == nil && then != nil {
			cmd = tea.Batch(cmd, then(m))
		}
		return cmd

	case execReqMsg:
		if l, ok := m.topModal().(*loginModal); ok && l.waiting {
			return m.handOver(msg.cmd, msg.why, msg.reply) // already agreed to
		}
		m.pushModal(&termModal{cmd: msg.cmd, why: msg.why, reply: msg.reply})
		return nil
	case execDoneMsg:
		msg.reply <- msg.err
		return nil
	case askReqMsg:
		m.pushModal(newAskModal(m, msg))
		return nil
	case askCancelMsg:
		m.closeModalWhere(func(md modal) bool {
			a, ok := md.(*askModal)
			if ok && a.id == msg.id {
				a.wipe()
				return true
			}
			return false
		})
		return nil

	case planMsg:
		return m.onPlan(msg)
	case secretSavedMsg:
		return m.onSecretSaved(msg)
	case runStepMsg, runLineMsg, runOutMsg, runDoneMsg:
		return m.onRun(msg)
	case loginDoneMsg, saveDoneMsg, apiProbeMsg:
		// handled by the modal or tab that started them
		return m.routeResult(msg)

	case tea.PasteMsg:
		if md := m.topModal(); md != nil {
			if p, ok := md.(interface{ paste(string) }); ok {
				p.paste(msg.Content)
			}
			return nil
		}
		if m.tab == TabSettings && m.screen == screenDashboard {
			return m.setTab.paste(m, msg.Content)
		}
		return nil

	case tea.KeyPressMsg:
		return m.onKey(msg)
	}
	// Let an editing text input blink its cursor and so on.
	if m.tab == TabSettings && m.setTab.editing {
		return m.setTab.passThrough(m, msg)
	}
	return nil
}

func (m *model) routeResult(msg tea.Msg) tea.Cmd {
	for i := len(m.modals) - 1; i >= 0; i-- {
		if r, ok := m.modals[i].(interface {
			result(*model, tea.Msg) (bool, tea.Cmd)
		}); ok {
			if handled, cmd := r.result(m, msg); handled {
				return cmd
			}
		}
	}
	if s, ok := msg.(saveDoneMsg); ok {
		return m.setTab.onSaved(m, s)
	}
	return nil
}

// --- modals -------------------------------------------------------------------

// modal is anything drawn as a box on top of the current screen. The top one
// gets every key.
type modal interface {
	key(m *model, k tea.KeyPressMsg) (closeIt bool, cmd tea.Cmd)
	view(m *model, w int) (title string, lines []string, footer []hint)
}

func (m *model) pushModal(md modal) { m.modals = append(m.modals, md) }

func (m *model) topModal() modal {
	if len(m.modals) == 0 {
		return nil
	}
	return m.modals[len(m.modals)-1]
}

func (m *model) popModal() {
	if len(m.modals) > 0 {
		m.modals = m.modals[:len(m.modals)-1]
	}
}

func (m *model) closeModalWhere(f func(modal) bool) {
	out := m.modals[:0]
	for _, md := range m.modals {
		if !f(md) {
			out = append(out, md)
		}
	}
	m.modals = out
}

// --- keys ---------------------------------------------------------------------

// scrollKey: shift with an arrow, and [ and ], are Page Up and Page Down on
// every screen. Many keyboards lack those, and some terminals don't report
// shift with an arrow. While text is typed, [ and ] are characters.
func (m *model) scrollKey(k tea.KeyPressMsg) tea.KeyPressMsg {
	typing := m.screen == screenDashboard && m.tab == TabSettings && m.setTab.editing
	if md := m.topModal(); md != nil {
		_, typing = md.(interface{ paste(string) })
	}
	switch s := k.String(); {
	case s == "shift+up", s == "[" && !typing:
		return tea.KeyPressMsg{Code: tea.KeyPgUp}
	case s == "shift+down", s == "]" && !typing:
		return tea.KeyPressMsg{Code: tea.KeyPgDown}
	}
	return k
}

func (m *model) onKey(k tea.KeyPressMsg) tea.Cmd {
	k = m.scrollKey(k)
	if md := m.topModal(); md != nil {
		closeIt, cmd := md.key(m, k)
		if closeIt {
			m.closeModalWhere(func(x modal) bool { return x == md })
		}
		return cmd
	}
	key := k.String()
	switch m.screen {
	case screenReview:
		return m.reviewKey(k)
	case screenRun:
		return m.runKey(k)
	}

	// The settings editor takes every key while a field is being edited.
	if m.tab == TabSettings && m.setTab.editing {
		return m.setTab.editKey(m, k)
	}

	m.flash = ""
	switch key {
	case "ctrl+c", "q":
		if len(m.saving) > 0 {
			m.setFlash(lvWarn, "A secret is still being saved. Try again in half a minute.")
			return nil
		}
		if m.run != nil && !m.run.finished() {
			m.pushModal(confirmQuit())
			return nil
		}
		if m.tab == TabSettings && m.setTab.dirty && key == "q" {
			m.pushModal(&confirmModal{
				title: "Quit without saving?",
				text:  "Your unsaved settings will be lost.",
				yes:   "quit and throw the changes away",
				no:    "stay here",
				onYes: func(*model) tea.Cmd { return tea.Quit },
			})
			return nil
		}
		return tea.Quit
	case "?":
		m.pushModal(&helpModal{})
		return nil
	case "1":
		m.tab = TabHosts
		return nil
	case "2":
		m.tab = TabSecrets
		return nil
	case "3":
		m.tab = TabNAS
		return nil
	case "4":
		m.tab = TabSettings
		return nil
	case "5":
		m.tab = TabCerts
		return nil
	case "tab":
		m.tab = (m.tab + 1) % 5
		return nil
	case "shift+tab":
		m.tab = (m.tab + 4) % 5
		return nil
	case "p":
		if m.run != nil {
			m.screen = screenRun
			m.run.resize(m)
			return nil
		}
	}
	switch m.tab {
	case TabHosts:
		return m.hosts.key(m, k)
	case TabSecrets:
		return m.secrets.key(m, k)
	case TabNAS:
		return m.nasTab.key(m, k)
	case TabSettings:
		return m.setTab.key(m, k)
	case TabCerts:
		return m.certs.key(m, k)
	}
	return nil
}

// running reports whether a plan is in flight; actions are refused then.
func (m *model) running() bool { return m.run != nil && !m.run.finished() }

func (m *model) refuseWhileRunning() bool {
	if m.running() {
		m.setFlash(lvWarn, "A plan is still running. Press p to watch it.")
		return true
	}
	if len(m.saving) > 0 {
		m.setFlash(lvWarn, "A secret is still being saved. Try again in half a minute.")
		return true
	}
	return false
}

// connect logs in to a node (or the entry node, for ""), handing the
// terminal to ssh if it has to ask something.
func (m *model) connect(node string) tea.Cmd {
	if m.connecting != "" {
		return nil
	}
	m.connecting = node
	if node == "" {
		m.connecting = "\x00"
	}
	b, ctx := m.b, m.ctx
	return func() tea.Msg {
		return connectDoneMsg{node: node, err: b.Connect(ctx, node)}
	}
}

func nodeLabel(n string) string {
	if n == "" {
		return "the entry node"
	}
	return n
}

func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func roleRank(r state.Role) int {
	switch r {
	case state.Viewer:
		return 1
	case state.Editor:
		return 2
	}
	return 0
}

// withRole runs then right away if the session is good enough, otherwise
// asks for a login first.
func (m *model) withRole(role state.Role, why string, then func(*model) tea.Cmd) tea.Cmd {
	if roleRank(m.b.Session()) >= roleRank(role) {
		return then(m)
	}
	m.pushModal(&loginModal{role: role, why: why, then: then, passCLI: m.b.PassCLILogin()})
	return nil
}

// --- view ---------------------------------------------------------------------

func (m *model) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	v.WindowTitle = "nixlxc"
	return v
}

// render draws the whole screen as exactly m.h lines of m.w cells.
func (m *model) render() string {
	w, h := m.w, m.h
	if w < 20 || h < 6 {
		return "The terminal is too small. Make it at least 80 by 24."
	}
	var lines []string
	switch m.screen {
	case screenReview:
		lines = m.reviewView(w, h)
	case screenRun:
		lines = m.runView(w, h)
	default:
		lines = m.dashboardView(w, h)
	}
	lines = m.th.block(lines, w, h)
	if q, ok := m.topModal().(*qrModal); ok {
		lines = m.th.block(q.fullScreen(m, w, h), w, h)
	} else if md := m.topModal(); md != nil {
		lines = m.overlay(lines, md, w, h)
	}
	return strings.Join(lines, "\n")
}

func (m *model) dashboardView(w, h int) []string {
	out := []string{m.tabBar(w), m.th.hline(w)}
	foot := m.footerLines(w, m.dashboardHints(), 2)
	bodyH := h - 3 - len(foot)
	var body []string
	switch m.tab {
	case TabHosts:
		body = m.hosts.view(m, w, bodyH)
	case TabSecrets:
		body = m.secrets.view(m, w, bodyH)
	case TabNAS:
		body = m.nasTab.view(m, w, bodyH)
	case TabSettings:
		body = m.setTab.view(m, w, bodyH)
	case TabCerts:
		body = m.certs.view(m, w, bodyH)
	}
	out = append(out, m.th.block(body, w, bodyH)...)
	out = append(out, m.statusLine(w))
	out = append(out, foot...)
	return out
}

// statusLine is the line above the key hints: a message about the last
// thing that happened, or a running plan.
func (m *model) statusLine(w int) string {
	if m.run != nil && !m.run.finished() {
		return m.th.trunc(m.th.mark(lvBusy, "Running: "+m.run.plan.Title+". Press p to watch it.", m.frame), w)
	}
	if m.run != nil && m.screen == screenDashboard && m.run.err != nil && !m.run.seen {
		return m.th.trunc(m.th.mark(lvBad, "The last plan failed. Press p to see what happened.", 0), w)
	}
	if m.flash != "" {
		return m.th.trunc(m.th.mark(m.flashL, m.flash, m.frame), w)
	}
	return m.th.hline(w)
}

func (m *model) tabBar(w int) string {
	type tb struct {
		name  string
		l     level
		long  string
		short string
	}
	tabs := []tb{}
	for t := TabHosts; t <= TabCerts; t++ {
		name, l, long, short := m.badge(t)
		tabs = append(tabs, tb{name, l, long, short})
	}
	// mode 0: every badge in words; 1: the open tab in words, the others
	// as a count; 2: counts only; 3: symbols only.
	build := func(mode int) string {
		var parts []string
		for i, t := range tabs {
			label := itoa(i+1) + " " + t.name
			if Tab(i) == m.tab {
				label = m.th.tabOn.Render(label)
			} else {
				label = m.th.tabOff.Render(label)
			}
			text := t.short
			switch {
			case mode == 0, mode == 1 && Tab(i) == m.tab:
				text = t.long
			case mode == 3:
				text = ""
			}
			parts = append(parts, label+" "+m.th.mark(t.l, text, m.frame))
		}
		return strings.Join(parts, "   ")
	}
	title := m.th.title.Render("nixlxc")
	for mode := 0; mode <= 3; mode++ {
		s := build(mode)
		if width(title)+3+width(s) <= w {
			return title + "   " + s
		}
		if width(s) <= w {
			return s
		}
	}
	return m.th.trunc(build(3), w)
}

// hint is one key and what it does, for the footer.
type hint struct{ key, desc string }

func (m *model) renderHints(hs []hint) string {
	parts := make([]string, len(hs))
	for i, h := range hs {
		parts[i] = m.th.keyStyle.Render(h.key) + " " + h.desc
	}
	return strings.Join(parts, "   ")
}

// footer is the key hints on one line, dropping the least important ones
// (just before help and quit) until it fits.
func (m *model) footer(w int, hints []hint) string {
	hs := append([]hint(nil), hints...)
	for len(hs) > 2 && width(m.renderHints(hs)) > w {
		hs = append(hs[:len(hs)-3], hs[len(hs)-2:]...)
	}
	return m.th.trunc(m.renderHints(hs), w)
}

// footerLines packs the hints into up to maxLines lines.
func (m *model) footerLines(w int, hints []hint, maxLines int) []string {
	if width(m.renderHints(hints)) <= w || maxLines < 2 {
		return []string{m.footer(w, hints)}
	}
	var lines []string
	var cur []hint
	for i, h := range hints {
		try := append(append([]hint(nil), cur...), h)
		if len(cur) > 0 && width(m.renderHints(try)) > w {
			lines = append(lines, m.renderHints(cur))
			cur = nil
			if len(lines) == maxLines-1 {
				return append(lines, m.footer(w, hints[i:]))
			}
		}
		cur = append(cur, h)
	}
	return append(lines, m.th.trunc(m.renderHints(cur), w))
}

func (m *model) dashboardHints() []hint {
	var hs []hint
	switch m.tab {
	case TabHosts:
		hs = m.hosts.hints(m)
	case TabSecrets:
		hs = m.secrets.hints(m)
	case TabNAS:
		hs = m.nasTab.hints(m)
	case TabSettings:
		hs = m.setTab.hints(m)
	case TabCerts:
		hs = m.certs.hints(m)
	}
	if m.tab == TabSettings && m.setTab.editing {
		return hs
	}
	if m.run != nil {
		if m.run.finished() {
			hs = append(hs, hint{"p", "show the last plan's result"})
		} else {
			hs = append(hs, hint{"p", "show the running plan"})
		}
	}
	hs = append(hs, hint{"?", "help"}, hint{"q", "quit"})
	return hs
}

// overlay draws a modal box centred on top of the screen lines.
func (m *model) overlay(base []string, md modal, w, h int) []string {
	bw := min(w-4, 96)
	if w <= 90 {
		bw = w
	}
	if bw < 30 {
		bw = w
	}
	inner := bw - 4
	title, body, hints := md.view(m, inner)
	maxBody := h - 6
	if len(body) > maxBody {
		body = append(body[:maxBody-1], m.th.dim.Render("(more below; make the window taller)"))
	}
	var box []string
	hz, c1, c2, c3, c4, side := "─", "┌", "┐", "└", "┘", "│"
	if m.th.ascii {
		hz, c1, c2, c3, c4, side = "-", "+", "+", "+", "+", "|"
	}
	tl := m.th.trunc(" "+title+" ", bw-4)
	top := m.th.accent.Render(c1+hz) + m.th.title.Render(tl) +
		m.th.accent.Render(strings.Repeat(hz, max(0, bw-3-width(tl)))+c2)
	bot := c3 + strings.Repeat(hz, bw-2) + c4
	box = append(box, top)
	pad := func(s string) string {
		return m.th.accent.Render(side) + " " + m.th.fit(s, inner) + " " + m.th.accent.Render(side)
	}
	box = append(box, pad(""))
	for _, l := range body {
		box = append(box, pad(l))
	}
	box = append(box, pad(""))
	if len(hints) > 0 {
		for _, fl := range m.footerLines(inner, hints, 2) {
			box = append(box, pad(fl))
		}
	}
	box = append(box, m.th.accent.Render(bot))

	y := (h - len(box)) / 2
	if y < 0 {
		y = 0
	}
	x := (w - bw) / 2
	out := append([]string(nil), base...)
	for i, l := range box {
		r := y + i
		if r >= len(out) {
			break
		}
		left := ansi.Cut(out[r], 0, x)
		right := ansi.Cut(out[r], x+bw, w)
		out[r] = left + "\x1b[m" + l + "\x1b[m" + right
	}
	return out
}

// errText: an error as the rest of a sentence: on one line, ending in a
// full stop (Go errors have neither a capital letter nor a full stop).
func errText(err error) string {
	return endSentence(oneLine(err.Error()))
}

// errSentence: an error on its own, as sentences. Line breaks are kept. It
// starts with a capital letter unless it starts with a "name:" prefix (host
// and app names are lower case).
func errSentence(err error) string {
	s := endSentence(strings.TrimSpace(err.Error()))
	if first, _, _ := strings.Cut(s, " "); !strings.HasSuffix(first, ":") {
		s = upperFirst(s)
	}
	return s
}

func endSentence(s string) string {
	if s != "" && !strings.HasSuffix(s, ".") && !strings.HasSuffix(s, "?") && !strings.HasSuffix(s, "!") {
		s += "."
	}
	return s
}
