package tui

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/KleinDev0/NixOS/cli/state"
)

// --- a one-line input ------------------------------------------------------------

// lineInput is a minimal text input. When masked, its value is never drawn:
// only one dot per character. wipe overwrites the buffer.
type lineInput struct {
	buf    []rune
	masked bool
}

func (in *lineInput) key(k tea.KeyPressMsg) bool {
	switch k.String() {
	case "backspace", "ctrl+h":
		if len(in.buf) > 0 {
			in.buf[len(in.buf)-1] = 0
			in.buf = in.buf[:len(in.buf)-1]
		}
		return true
	case "ctrl+u", "ctrl+w":
		in.wipe()
		return true
	}
	if k.Text != "" && !k.Mod.Contains(tea.ModCtrl) && !k.Mod.Contains(tea.ModAlt) {
		for _, r := range k.Text {
			if r >= ' ' && r != 0x7f {
				in.buf = append(in.buf, r)
			}
		}
		return true
	}
	return false
}

func (in *lineInput) paste(s string) {
	for _, r := range s {
		if r == '\n' || r == '\r' {
			continue
		}
		if r >= ' ' && r != 0x7f {
			in.buf = append(in.buf, r)
		}
	}
}

func (in *lineInput) value() string { return string(in.buf) }
func (in *lineInput) empty() bool   { return len(in.buf) == 0 }

func (in *lineInput) wipe() {
	for i := range in.buf {
		in.buf[i] = 0
	}
	in.buf = nil
}

func (in *lineInput) view(th theme, focused bool, w int) string {
	var s string
	if in.masked {
		dot := "•"
		if th.ascii {
			dot = "*"
		}
		n := len(in.buf)
		shown := min(n, max(1, w-16))
		s = strings.Repeat(dot, shown)
		if n > 0 {
			s += th.dim.Render(fmt.Sprintf("  (%d %s)", n, plural(n, "character", "characters")))
		}
	} else {
		s = string(in.buf)
		if width(s) > w-1 {
			s = th.ellipsis() + string([]rune(s)[len([]rune(s))-(w-2):])
		}
	}
	if focused {
		s += th.accent.Render("▏")
		if th.ascii {
			s = strings.TrimSuffix(s, th.accent.Render("▏")) + th.accent.Render("_")
		}
	} else if in.empty() {
		s = th.dim.Render("(empty)")
	}
	return s
}

// scrollText shows a long help text in a window of h lines.
type scrollText struct {
	off int
}

func (s *scrollText) key(k tea.KeyPressMsg) bool {
	switch k.String() {
	case "up":
		s.off--
	case "down":
		s.off++
	case "pgup":
		s.off -= 5
	case "pgdown":
		s.off += 5
	default:
		return false
	}
	if s.off < 0 {
		s.off = 0
	}
	return true
}

func (s *scrollText) window(th theme, lines []string, h int) []string {
	if h < 2 {
		h = 2
	}
	if len(lines) <= h {
		s.off = 0
		return lines
	}
	if s.off > len(lines)-h+1 {
		s.off = len(lines) - h + 1
	}
	vis := lines[s.off : s.off+h-1]
	more := fmt.Sprintf("(lines %d to %d of %d; %s and %s scroll this text)", s.off+1, s.off+h-1, len(lines), th.arrowUp(), th.arrowDown())
	return append(append([]string(nil), vis...), th.dim.Render(more))
}

// modalHeight is how many body lines a modal can use.
func (m *model) modalHeight() int { return max(6, m.h-8) }

// --- busy ------------------------------------------------------------------------

type busyModal struct {
	gen  int
	text string
}

func (b *busyModal) animating() bool { return true }

func (b *busyModal) key(m *model, k tea.KeyPressMsg) (bool, tea.Cmd) {
	if k.String() == "esc" {
		m.setFlash(lvUnknown, "Stopped working out the plan. Nothing was changed.")
		return true, nil
	}
	if k.String() == "ctrl+c" {
		return true, tea.Quit
	}
	return false, nil
}

func (b *busyModal) view(m *model, w int) (string, []string, []hint) {
	return "Working it out", []string{
			m.th.mark(lvBusy, b.text, m.frame),
			"",
			m.th.dim.Render("This only reads. Nothing changes until you accept the plan."),
		},
		[]hint{{"esc", "never mind"}}
}

// --- message ---------------------------------------------------------------------

type messageModal struct {
	title string
	l     level
	text  string
	plain bool // no status symbol: instructions, not a result
	st    scrollText
}

func (mm *messageModal) key(m *model, k tea.KeyPressMsg) (bool, tea.Cmd) {
	if mm.st.key(k) {
		return false, nil
	}
	switch k.String() {
	case "enter", "esc", "q", "space":
		return true, nil
	}
	return false, nil
}

func (mm *messageModal) view(m *model, w int) (string, []string, []hint) {
	lines := wrapIndent(m.th.glyph(mm.l, 0)+" ", mm.text, w)
	if mm.plain {
		lines = wrapHelp(mm.text, w)
	}
	return mm.title, mm.st.window(m.th, lines, m.modalHeight()), []hint{{"enter", "close"}}
}

// --- confirm ---------------------------------------------------------------------

type confirmModal struct {
	title, text string
	yes, no     string
	onYes       func(*model) tea.Cmd
	stopsRun    bool
}

func (c *confirmModal) key(m *model, k tea.KeyPressMsg) (bool, tea.Cmd) {
	switch k.String() {
	case "y", "Y":
		return true, c.onYes(m)
	case "n", "N", "esc":
		return true, nil
	}
	return false, nil
}

func (c *confirmModal) view(m *model, w int) (string, []string, []hint) {
	return c.title, wrapLines(c.text, w), []hint{{"y", c.yes}, {"n", c.no}}
}

// --- help ------------------------------------------------------------------------

type helpModal struct{ st scrollText }

func (hm *helpModal) key(m *model, k tea.KeyPressMsg) (bool, tea.Cmd) {
	if hm.st.key(k) {
		return false, nil
	}
	switch k.String() {
	case "?", "esc", "q", "enter":
		return true, nil
	}
	return false, nil
}

func (hm *helpModal) view(m *model, w int) (string, []string, []hint) {
	th := m.th
	var l []string
	sec := func(s string) { l = append(l, "", th.bold.Render(s)) }
	row := func(k, d string) { l = append(l, wrapIndent("  "+th.fit(th.keyStyle.Render(k), 12)+" ", d, w)...) }
	l = append(l, wrapLines("Every tab shows a table and, for the selected row, the details. Reading never changes anything. Every change is shown first as a plan, and only happens when you press y on it.", w)...)
	switch {
	case m.screen == screenReview:
		sec("Reviewing a plan")
		row("y", "accept the plan and run it")
		row("esc", "go back; nothing is changed")
	case m.screen == screenRun:
		sec("A running plan")
		row("esc", "go back to the dashboard while it keeps running")
		row("ctrl+c", "stop it (you are asked first)")
		row("end", "follow the end of the output again")
	case m.tab == TabHosts:
		sec("Hosts")
		row("space", "select or unselect a host that is not deployed yet")
		row("d", "deploy the selected hosts, or the host under the cursor")
		row("u", "update a running container from the repo")
		row("e", "change the tailnet name, and the port that port 80 leads to")
		row("s", "send the secrets again and restart its services")
		row("j", "join the container to the tailnet, or join it again")
		row("t", "include the host in the tailnet, or leave it out")
		row("c", "log in to a node when it needs a password; ssh asks for it")
		row("esc", "clear the selection")
	case m.tab == TabSecrets:
		sec("Secrets")
		row("c", "log in to Proton Pass and check every item")
		row("f", "go to the next missing field and enter its value")
		row("e", "enter a new value for the selected field (enter does the same)")
		row("", "A value is saved to Proton Pass as soon as you confirm it, one field at a time.")
		row("l", "log out of Proton Pass")
	case m.tab == TabNAS:
		sec("NAS")
		row("a", "install or repair the mounts for the selected app on every node")
		row("A", "do that for every app")
		row("e", "change the selected app's export path on the NAS")
		row("c", "log in to a node that needs a password")
	case m.tab == TabSettings:
		sec("Settings")
		row("enter", "change the selected setting")
		row("s", "save the changes")
		row("u", "undo the changes that are not saved yet")
		row("d", "remove a custom path, so the default is used, or a custom path no host uses")
		if m.apiBackend() != nil {
			sec("Proxmox API settings")
			row("t", "test the connection with the values on the screen, saved or not")
			row("h", "read how to create the read-only API token")
			row("x", "remove the API token from the settings (saved with s)")
			row("p", "in the test window: pin the fingerprint the server presented, after comparing it with the node's own")
		}
	}
	sec("Symbols")
	l = append(l, "  "+th.mark(lvGood, "good", 0)+"   "+th.mark(lvWarn, "needs attention", 0)+"   "+th.mark(lvBad, "wrong or missing", 0))
	l = append(l, "  "+th.mark(lvUnknown, "not checked yet, or unknown", 0)+"   "+th.mark(lvBusy, "in progress", m.frame))
	sec("Everywhere")
	row("1 2 3 4", "switch to the Hosts, Secrets, NAS or Settings tab")
	row("tab", "next tab (shift+tab goes back)")
	row(th.arrowUp()+" "+th.arrowDown(), "move the selection")
	row("pgup pgdn", "scroll the details of the selected row")
	row("r", "read everything again")
	row("p", "show the progress of the running or last plan")
	row("q", "quit")
	return "Help", hm.st.window(th, l, m.modalHeight()), []hint{{"esc", "close the help"}}
}

// --- handing the terminal to ssh or pass-cli --------------------------------------------

type termModal struct {
	cmd   *exec.Cmd
	why   string
	reply chan error
}

func (tm *termModal) key(m *model, k tea.KeyPressMsg) (bool, tea.Cmd) {
	switch k.String() {
	case "enter":
		return true, m.handOver(tm.cmd, tm.why, tm.reply)
	case "esc", "n":
		tm.reply <- state.ErrCancelled
		return true, nil
	}
	return false, nil
}

// handOver gives cmd the real terminal until it exits.
func (m *model) handOver(cmd *exec.Cmd, why string, reply chan error) tea.Cmd {
	c := &termCommand{cmd: cmd, why: why, width: m.w}
	return m.execFn(c, func(err error) tea.Msg { return execDoneMsg{reply: reply, err: err} })
}

func (tm *termModal) view(m *model, w int) (string, []string, []hint) {
	p := progName(tm.cmd)
	var l []string
	l = append(l, wrapLines(tm.why, w)...)
	l = append(l, "")
	l = append(l, wrapLines("When you press enter, the dashboard steps aside and "+p+" takes over this terminal. What you type then goes to "+p+" itself, not to nixlxc. The dashboard comes back as soon as "+p+" finishes.", w)...)
	return p + " needs to ask you something", l, []hint{{"enter", "hand the terminal to " + p}, {"esc", "cancel"}}
}

// --- a question from a running plan ---------------------------------------------------

type askModal struct {
	id    int64
	q     state.Prompt
	reply chan askAnswer
	in    lineInput
	st    scrollText
	err   string
}

func newAskModal(m *model, msg askReqMsg) *askModal {
	return &askModal{id: msg.id, q: msg.q, reply: msg.reply, in: lineInput{masked: msg.q.Hidden}}
}

func (a *askModal) wipe() { a.in.wipe() }

func (a *askModal) paste(s string) { a.in.paste(s) }

func (a *askModal) key(m *model, k tea.KeyPressMsg) (bool, tea.Cmd) {
	switch k.String() {
	case "enter":
		if a.in.empty() && !a.q.Optional {
			a.err = "An answer is needed here. Press esc to cancel the plan instead."
			return false, nil
		}
		v := a.in.value()
		a.in.wipe()
		a.reply <- askAnswer{value: v}
		return true, nil
	case "esc":
		a.in.wipe()
		a.reply <- askAnswer{err: state.ErrCancelled}
		return true, nil
	}
	if a.st.key(k) {
		return false, nil
	}
	a.err = ""
	a.in.key(k)
	return false, nil
}

func (a *askModal) view(m *model, w int) (string, []string, []hint) {
	th := m.th
	var help []string
	if a.q.Help != "" {
		help = wrapHelp(a.q.Help, w)
	}
	fixed := 4
	var l []string
	l = append(l, a.st.window(th, help, m.modalHeight()-fixed)...)
	if len(help) > 0 {
		l = append(l, "")
	}
	label := "Answer: "
	if a.q.Hidden {
		label = "Answer (hidden): "
	}
	l = append(l, th.bold.Render(label)+a.in.view(th, true, w-width(label)))
	if a.err != "" {
		l = append(l, th.mark(lvBad, a.err, 0))
	} else if a.q.Optional {
		l = append(l, th.dim.Render("You can leave this empty."))
	}
	return a.q.Title, l, []hint{{"enter", "answer"}, {"esc", "cancel the plan"}}
}

// --- logging in to Proton Pass ----------------------------------------------------------

type loginDoneMsg struct {
	role state.Role
	web  bool
	err  error
}

// loginModal explains the browser login and starts it. pass-cli runs on the
// real terminal: it prints the link and asks for the extra password itself.
type loginModal struct {
	role    state.Role // what is needed; the browser login can do everything
	why     string
	then    func(*model) tea.Cmd
	waiting bool
	err     string
}

func (l *loginModal) key(m *model, k tea.KeyPressMsg) (bool, tea.Cmd) {
	if l.waiting {
		return false, nil
	}
	switch k.String() {
	case "enter":
		l.waiting, l.err = true, ""
		b, ctx := m.b, m.ctx
		return false, func() tea.Msg { return loginDoneMsg{role: state.Editor, web: true, err: b.LoginWeb(ctx)} }
	case "t":
		m.pushModal(newTokenModal(m, l.role, l.why, l.then))
		return true, nil
	case "esc":
		m.setFlash(lvUnknown, "Not logged in, so nothing was done.")
		return true, nil
	}
	return false, nil
}

func (l *loginModal) animating() bool { return l.waiting }

func (l *loginModal) result(m *model, msg tea.Msg) (bool, tea.Cmd) {
	r, ok := msg.(loginDoneMsg)
	if !ok || !r.web || !l.waiting {
		return false, nil
	}
	l.waiting = false
	switch {
	case errors.Is(r.err, state.ErrCancelled):
		l.err = "The login was cancelled. Press enter to start it again."
		return true, nil
	case r.err != nil:
		l.err = "Not logged in: " + errText(r.err) + " Press enter to try again."
		return true, nil
	}
	m.closeModalWhere(func(md modal) bool { return md == l })
	m.setFlash(lvGood, "Logged in to Proton Pass. This login can read and write.")
	return true, m.loggedIn(l.then)
}

// loggedIn goes on with what the login was for, and checks the items if
// they haven't been.
func (m *model) loggedIn(then func(*model) tea.Cmd) tea.Cmd {
	cmd := then(m)
	if !m.audit.loading && !m.audit.have {
		cmd = tea.Batch(cmd, m.loadAudit())
	}
	return cmd
}

func (l *loginModal) view(m *model, w int) (string, []string, []hint) {
	th := m.th
	intro := "A Proton Pass login is needed"
	if l.why != "" {
		intro += " " + l.why
	}
	out := wrapLines(intro+". Press enter and pass-cli takes over this terminal:", w)
	out = append(out, "")
	for i, s := range []string{
		"It prints a link. Open it in your browser and log in to Proton.",
		"If your account has an extra password, type it here when pass-cli asks.",
		"The dashboard comes back by itself, logged in.",
	} {
		out = append(out, wrapIndent(fmt.Sprintf("  %d. ", i+1), s, w)...)
	}
	out = append(out, "")
	for _, s := range wrapLines("There is nothing to create first. This login can read and change your whole Proton Pass account; nixlxc uses it only for the items on the Secrets tab, keeps it in memory, and logs out when it quits. To limit it to one vault, press t and use an access token.", w) {
		out = append(out, th.dim.Render(s))
	}
	switch {
	case l.waiting:
		out = append(out, "", th.mark(lvBusy, "Logging in.", m.frame))
		return "Log in to Proton Pass", out, nil
	case l.err != "":
		out = append(out, "")
		out = append(out, wrapIndent(th.glyph(lvBad, 0)+" ", th.bad.Render(l.err), w)...)
	}
	return "Log in to Proton Pass", out, []hint{{"enter", "log in with the browser"}, {"t", "use an access token"}, {"esc", "cancel"}}
}

// --- Proton Pass token ----------------------------------------------------------------

type tokenModal struct {
	role     state.Role
	why      string
	then     func(*model) tea.Cmd
	in       lineInput
	help     string
	st       scrollText
	checking bool
	err      string
}

func newTokenModal(m *model, role state.Role, why string, then func(*model) tea.Cmd) *tokenModal {
	return &tokenModal{role: role, why: why, then: then, in: lineInput{masked: true}, help: m.b.TokenHelp(role)}
}

func (t *tokenModal) animating() bool { return t.checking }

func (t *tokenModal) paste(s string) {
	if !t.checking {
		t.in.paste(s)
	}
}

func (t *tokenModal) key(m *model, k tea.KeyPressMsg) (bool, tea.Cmd) {
	if t.checking {
		if k.String() == "esc" {
			return true, nil
		}
		return false, nil
	}
	switch k.String() {
	case "esc":
		t.in.wipe()
		m.setFlash(lvUnknown, "No token was given, so nothing was done.")
		return true, nil
	case "enter":
		if t.in.empty() {
			t.err = "Paste the token first, then press enter."
			return false, nil
		}
		token := t.in.value()
		t.in.wipe()
		t.checking = true
		t.err = ""
		b, ctx, role := m.b, m.ctx, t.role
		return false, func() tea.Msg {
			err := b.Login(ctx, role, token)
			return loginDoneMsg{role: role, err: err}
		}
	}
	if t.st.key(k) {
		return false, nil
	}
	t.err = ""
	t.in.key(k)
	return false, nil
}

func (t *tokenModal) result(m *model, msg tea.Msg) (bool, tea.Cmd) {
	r, ok := msg.(loginDoneMsg)
	if !ok || r.web || !t.checking || r.role != t.role {
		return false, nil
	}
	t.checking = false
	if r.err != nil {
		t.err = "Proton Pass did not accept the token: " + errText(r.err)
		return true, nil
	}
	m.closeModalWhere(func(md modal) bool { return md == t })
	m.setFlash(lvGood, "Logged in to Proton Pass with a "+string(r.role)+" token.")
	return true, m.loggedIn(t.then)
}

func (t *tokenModal) view(m *model, w int) (string, []string, []hint) {
	th := m.th
	var l []string
	intro := "A Proton Pass " + string(t.role) + " token is needed"
	if t.why != "" {
		intro += " " + t.why
	}
	intro += ". It is only kept in memory for this session."
	l = append(l, wrapLines(intro, w)...)
	l = append(l, "")
	help := wrapHelp(t.help, w)
	fixed := len(l) + 4
	l = append(l, t.st.window(th, help, m.modalHeight()-fixed)...)
	l = append(l, "")
	l = append(l, th.bold.Render("Token: ")+t.in.view(th, !t.checking, w-7))
	switch {
	case t.checking:
		l = append(l, th.mark(lvBusy, "Checking the token with Proton Pass.", m.frame))
	case t.err != "":
		l = append(l, wrapIndent(th.glyph(lvBad, 0)+" ", th.bad.Render(t.err), w)...)
	default:
		l = append(l, th.dim.Render("Paste it here. It is never shown."))
	}
	return "Proton Pass " + string(t.role) + " token", l, []hint{{"enter", "log in"}, {"esc", "cancel"}}
}

// --- entering a secret value -------------------------------------------------------------

type entryTarget struct {
	vault, item string
	template    string // the template that reads it, for when it says nothing about the value
	field       state.FieldAudit
}

func (t entryTarget) key() [3]string { return [3]string{t.vault, t.item, t.field.Name} }

// secretEntryModal takes the value of one field and saves it right away.
// When saving fails, what was typed is kept, so it can be tried again.
type secretEntryModal struct {
	t      entryTarget
	a, b   lineInput
	focus  int
	err    string
	saving bool
}

func newSecretEntry(t entryTarget) *secretEntryModal {
	return &secretEntryModal{t: t, a: lineInput{masked: true}, b: lineInput{masked: true}}
}

func (s *secretEntryModal) animating() bool { return s.saving }

func (s *secretEntryModal) wipe() {
	s.a.wipe()
	s.b.wipe()
}

func (s *secretEntryModal) paste(p string) {
	switch {
	case s.saving:
	case s.focus == 0:
		s.a.paste(p)
	default:
		s.b.paste(p)
	}
}

type secretSavedMsg struct {
	from  *secretEntryModal
	field string
	item  state.ItemAudit
	err   error
}

// save stores the fields now. The session is checked again: it may have
// ended since the box was opened.
func (s *secretEntryModal) save(m *model, fields map[string]state.FieldInput) (bool, tea.Cmd) {
	if m.running() {
		s.err = "A plan is still running. Wait for it to finish, then press enter again."
		return false, nil
	}
	s.err = ""
	return false, m.withRole(state.Editor, "to save this value", func(m *model) tea.Cmd {
		s.saving = true
		m.saving[s.t.key()] = true
		b, ctx, name := m.b, m.ctx, s.t.field.Name
		w := state.SecretWrite{Vault: s.t.vault, Item: s.t.item, Fields: fields}
		return func() tea.Msg {
			it, err := b.SaveSecret(ctx, w)
			for f := range w.Fields {
				delete(w.Fields, f)
			}
			return secretSavedMsg{from: s, field: name, item: it, err: err}
		}
	})
}

// onSecretSaved shows the item's new state in the table, or what went
// wrong in the box the value was typed in.
func (m *model) onSecretSaved(msg secretSavedMsg) tea.Cmd {
	s := msg.from
	delete(m.saving, s.t.key())
	s.saving = false
	if msg.err != nil {
		s.err = msg.field + " was not saved: " + errText(msg.err) + " What you typed is still here: press enter to try again."
		open := false
		for _, md := range m.modals {
			open = open || md == modal(s)
		}
		if !open { // closed meanwhile: back, under whatever is open now
			m.modals = append([]modal{s}, m.modals...)
		}
		if m.b.Session() == state.NoRole {
			return nil
		}
		return m.loadAudit() // the item may have changed all the same
	}
	s.wipe()
	m.closeModalWhere(func(md modal) bool { return md == modal(s) })
	missing := 0
	for i := range m.items {
		if m.items[i].Vault == msg.item.Vault && m.items[i].Item == msg.item.Item {
			m.items[i] = msg.item
		}
		for _, f := range m.items[i].Fields {
			if f.State == state.FieldMissing && !m.isSaving(&m.items[i], f.Name) {
				missing++
			}
		}
	}
	text := msg.field + " is saved in Proton Pass."
	if missing > 0 {
		text += fmt.Sprintf(" %d still missing: press f for the next one.", missing)
	} else {
		text += " Nothing is missing any more."
	}
	m.setFlash(lvGood, text)
	return nil
}

func (s *secretEntryModal) key(m *model, k tea.KeyPressMsg) (bool, tea.Cmd) {
	if s.saving {
		if k.String() == "esc" {
			m.setFlash(lvBusy, s.t.field.Name+" is being saved. You can go on with the next one: press f.")
			return true, nil
		}
		return false, nil
	}
	name := s.t.field.Name
	switch k.String() {
	case "esc":
		s.wipe()
		m.setFlash(lvUnknown, name+" was not changed.")
		return true, nil
	case "tab", "down", "up", "shift+tab":
		s.focus = 1 - s.focus
		return false, nil
	case "ctrl+g":
		if !s.t.field.CanGenerate {
			s.err = "A random value is not valid for this field. Type the value instead."
			return false, nil
		}
		return s.save(m, map[string]state.FieldInput{name: {Generate: true}})
	case "ctrl+k":
		if s.t.field.State != state.FieldNotHidden {
			return false, nil
		}
		return s.save(m, nil)
	case "enter":
		if s.a.empty() && s.b.empty() {
			s.err = "Type the value twice, or press esc to leave the field as it is."
			return false, nil
		}
		if s.focus == 0 && s.b.empty() {
			s.focus = 1
			return false, nil
		}
		if s.a.value() != s.b.value() {
			s.wipe()
			s.focus = 0
			s.err = "The two values are different. Type them again."
			return false, nil
		}
		return s.save(m, map[string]state.FieldInput{name: {Value: s.a.value()}})
	}
	s.err = ""
	if s.focus == 0 {
		s.a.key(k)
	} else {
		s.b.key(k)
	}
	return false, nil
}

func (s *secretEntryModal) view(m *model, w int) (string, []string, []hint) {
	th := m.th
	t := s.t
	var l []string
	where := t.item
	if t.vault != "" {
		where = t.vault + " / " + t.item
	}
	l = append(l, th.dim.Render("Item: ")+where+th.dim.Render("   Field: ")+th.bold.Render(t.field.Name))
	l = append(l, "")
	if t.field.What != "" {
		l = append(l, wrapIndent(th.bold.Render("What it is: "), t.field.What, w)...)
	}
	switch {
	case t.field.GetIt != "":
		l = append(l, wrapIndent(th.bold.Render("Where to get it: "), t.field.GetIt, w)...)
	case t.template != "":
		l = append(l, wrapIndent(th.bold.Render("Where to get it: "), "The template "+t.template+" does not say. Look at what the service needs this value for, and add a \"# Get it:\" line above the field in the template so the next person knows.", w)...)
	default:
		l = append(l, wrapIndent(th.bold.Render("Where to get it: "), "The template does not say. Add a \"# Get it:\" line above the field in the template.", w)...)
	}
	l = append(l, "")
	if hasValue(t.field.State) {
		l = append(l, wrapIndent(th.glyph(lvWarn, 0)+" ", "This field already has a value. Saving a new one replaces it for good.", w)...)
	} else {
		l = append(l, th.mark(lvBad, "This field has no value yet.", 0))
	}
	l = append(l, "")
	lw := 15
	l = append(l, th.fit(th.bold.Render("Value"), lw)+s.a.view(th, s.focus == 0 && !s.saving, w-lw))
	l = append(l, th.fit(th.bold.Render("Type it again"), lw)+s.b.view(th, s.focus == 1 && !s.saving, w-lw))
	title := "Set " + t.field.Name
	switch {
	case s.saving:
		l = append(l, th.mark(lvBusy, "Saving it to Proton Pass and reading it back. This can take 20 seconds.", m.frame))
		return title, l, []hint{{"esc", "go on; it keeps saving"}}
	case s.err != "":
		l = append(l, wrapIndent(th.glyph(lvBad, 0)+" ", th.bad.Render(s.err), w)...)
	default:
		l = append(l, th.dim.Render("Values are never shown. Enter saves this one to Proton Pass right away."))
	}
	hs := []hint{{"enter", "save"}}
	if t.field.CanGenerate {
		hs = append(hs, hint{"ctrl+g", "generate a random value and save it"})
	}
	if t.field.State == state.FieldNotHidden {
		hs = append(hs, hint{"ctrl+k", "keep the value, store it hidden"})
	}
	return title, l, append(hs, hint{"esc", "cancel"})
}

// --- choosing a node --------------------------------------------------------------------

type nodeModal struct {
	intro  string
	nodes  []state.Node
	cur    int
	onPick func(m *model, node string) tea.Cmd
}

func newNodeModal(intro string, nodes []state.Node, onPick func(*model, string) tea.Cmd) *nodeModal {
	nm := &nodeModal{intro: intro, nodes: nodes, onPick: onPick, cur: -1}
	for i, n := range nodes {
		if n.Online && (nm.cur < 0 || n.Entry) {
			nm.cur = i
		}
	}
	return nm
}

func (nm *nodeModal) move(d int) {
	for i := nm.cur + d; i >= 0 && i < len(nm.nodes); i += d {
		if nm.nodes[i].Online {
			nm.cur = i
			return
		}
	}
}

func (nm *nodeModal) key(m *model, k tea.KeyPressMsg) (bool, tea.Cmd) {
	switch k.String() {
	case "up":
		nm.move(-1)
	case "down":
		nm.move(1)
	case "esc":
		return true, nil
	case "enter":
		if nm.cur < 0 {
			return false, nil
		}
		return true, nm.onPick(m, nm.nodes[nm.cur].Name)
	}
	return false, nil
}

func (nm *nodeModal) view(m *model, w int) (string, []string, []hint) {
	th := m.th
	l := wrapLines(nm.intro, w)
	l = append(l, "")
	for i, n := range nm.nodes {
		p := "  "
		if i == nm.cur {
			p = th.cursorMark() + " "
		}
		var s string
		switch {
		case !n.Online:
			s = th.mark(lvBad, n.Name+" (offline, cannot be chosen)", 0)
		case n.Entry:
			s = th.mark(lvGood, n.Name+" (the entry node)", 0)
		default:
			s = th.mark(lvGood, n.Name, 0)
		}
		if i == nm.cur {
			s = th.sel.Render(n.Name)
			if n.Entry {
				s += th.dim.Render(" (the entry node)")
			}
			s = th.glyph(lvGood, 0) + " " + s
		}
		l = append(l, p+s)
	}
	if nm.cur < 0 {
		l = append(l, "", th.mark(lvBad, "No node is online, so there is nowhere to deploy to.", 0))
	}
	return "Choose the node", l, []hint{{"enter", "use this node"}, {"esc", "cancel"}}
}

// --- editing one value (an export path) ----------------------------------------------------

type saveDoneMsg struct {
	tag  string
	errs []state.FieldError
	err  error
}

type inputModal struct {
	title  string
	intro  string
	help   string
	field  string // the FieldError.Field this edits
	in     lineInput
	saving bool
	errs   []string
	save   func(m *model, value string) tea.Cmd
	tag    string
}

func (im *inputModal) animating() bool { return im.saving }
func (im *inputModal) paste(s string)  { im.in.paste(s) }

func (im *inputModal) key(m *model, k tea.KeyPressMsg) (bool, tea.Cmd) {
	if im.saving {
		return false, nil
	}
	switch k.String() {
	case "esc":
		m.setFlash(lvUnknown, "Not changed.")
		return true, nil
	case "enter":
		im.saving = true
		im.errs = nil
		return false, im.save(m, strings.TrimSpace(im.in.value()))
	}
	im.errs = nil
	im.in.key(k)
	return false, nil
}

func (im *inputModal) result(m *model, msg tea.Msg) (bool, tea.Cmd) {
	r, ok := msg.(saveDoneMsg)
	if !ok || r.tag != im.tag || !im.saving {
		return false, nil
	}
	im.saving = false
	if r.err != nil {
		im.errs = []string{"Saving failed: " + errText(r.err)}
		return true, nil
	}
	if len(r.errs) > 0 {
		for _, e := range r.errs {
			im.errs = append(im.errs, e.Message)
		}
		return true, nil
	}
	m.closeModalWhere(func(md modal) bool { return md == im })
	return true, m.afterSettingsSaved("Saved. Press a to apply the new path on the nodes.")
}

func (im *inputModal) view(m *model, w int) (string, []string, []hint) {
	th := m.th
	l := wrapLines(im.intro, w)
	if im.help != "" {
		l = append(l, "")
		for _, x := range wrapLines(im.help, w) {
			l = append(l, th.dim.Render(x))
		}
	}
	l = append(l, "", th.bold.Render("Path: ")+im.in.view(th, !im.saving, w-6))
	switch {
	case im.saving:
		l = append(l, th.mark(lvBusy, "Saving.", m.frame))
	case len(im.errs) > 0:
		for _, e := range im.errs {
			l = append(l, wrapIndent(th.glyph(lvBad, 0)+" ", th.bad.Render(e), w)...)
		}
	default:
		l = append(l, th.dim.Render("Leave it empty to use the default path."))
	}
	return im.title, l, []hint{{"enter", "save"}, {"esc", "cancel"}}
}

// saveSettings saves s in the background and reports with tag.
func (m *model) saveSettings(s state.Settings, tag string) tea.Cmd {
	b := m.b
	return func() tea.Msg {
		errs, err := b.SaveSettings(s)
		return saveDoneMsg{tag: tag, errs: errs, err: err}
	}
}

// afterSettingsSaved re-reads the settings, then everything that depends
// on them.
func (m *model) afterSettingsSaved(note string) tea.Cmd {
	m.setFlash(lvGood, note)
	b := m.b
	return func() tea.Msg {
		var l localMsg
		l.inv, l.invErr = b.Inventory()
		l.settings, l.setErr = b.Settings()
		l.items, l.itemsErr = b.SecretsInventory()
		l.thenRemote = true
		return l
	}
}
