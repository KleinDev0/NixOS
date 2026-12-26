package tui

// The Certs tab: the setup of the internal CA as a checklist, and how
// to make each kind of device trust it, with a QR code for the phone.

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"rsc.io/qr"

	"github.com/KleinDev0/NixOS/cli/state"
)

type tlsMsg struct {
	gen  int
	snap state.TLSSnapshot
	err  error
}

func (m *model) loadTLS() tea.Cmd {
	tb, ok := m.b.(state.TLSBackend)
	if !ok {
		return nil
	}
	gen, ctx := m.tlsSrc.start(), m.ctx
	return func() tea.Msg {
		s, err := tb.TLS(ctx)
		return tlsMsg{gen: gen, snap: s, err: err}
	}
}

// device: how one kind of device is made to trust the root.
type device struct {
	name  string
	phone bool // it can scan the QR code
	pem   bool // it wants the PEM file
	steps []string
}

func devices(s *state.TLSSnapshot) []device {
	check := "Compare the SHA-256 fingerprint with the one below before you accept it."
	return []device{
		{name: "Android", phone: true, steps: []string{
			"Scan the QR code, or open the link, to download the certificate.",
			"Open Settings and search for \"CA certificate\". It is under Security & privacy, Encryption & credentials, Install a certificate.",
			"Android offers several kinds. Tap \"CA certificate\", not \"VPN & app user certificate\" or \"Wi-Fi certificate\": those don't work for this.",
			"Android warns that your data won't be private. That is expected. Tap Install anyway and choose root.cer.",
			"Check it: under Trusted credentials, User, Homelab Root CA must be listed. Tap it and compare the SHA-256 fingerprint with the one below. Remove it if they differ.",
			"Close the browser fully and open it again.",
			"Open the address with https:// in front. If the browser names Homelab Intermediate CA as the issuer, that is right.",
			"Repeat this in every user profile that needs it: each one on the phone has its own certificates.",
			"In Symfonium and Immich, change the server address to the https one. If an app refuses it, keep http, or turn on its option to ignore the certificate.",
		}},
		{name: "Windows", steps: []string{
			"Open the link to download root.cer.",
			"In the download folder, run certutil -hashfile root.cer SHA256 and compare the result with the fingerprint below.",
			"Open the file and choose Install Certificate, Current User, Place all certificates in the following store.",
			"Browse to Trusted Root Certification Authorities, then finish and answer Yes.",
			"Restart the browser.",
		}},
		{name: "NixOS", pem: true, steps: []string{
			"The hosts in this repo have it already.",
			"On another machine, download the file next to its configuration: curl -fLo root.pem " + s.PEMURL,
			"Show its fingerprint and compare it with the one below: openssl x509 -in root.pem -noout -fingerprint -sha256",
			"Add this to the configuration: security.pki.certificateFiles = [ ./root.pem ];",
			"Rebuild, then restart the browser.",
		}},
		{name: "Other Linux", pem: true, steps: []string{
			"Download it: curl -fLo homelab-root.crt " + s.PEMURL,
			"Show its fingerprint and compare it with the one below: openssl x509 -in homelab-root.crt -noout -fingerprint -sha256",
			"Debian and Ubuntu: sudo cp homelab-root.crt /usr/local/share/ca-certificates/ && sudo update-ca-certificates",
			"Fedora and Arch: sudo trust anchor homelab-root.crt",
			"Browsers may keep their own list: see Firefox.",
		}},
		{name: "Firefox", steps: []string{
			"Only needed where Firefox doesn't use the system's list, mostly on Linux.",
			"Open the link to download root.cer.",
			"Open Settings, search for certificates, and choose View Certificates, Authorities, Import.",
			"Choose root.cer, tick \"Trust this CA to identify websites\", and use View to compare the fingerprint with the one below.",
		}},
		{name: "Mac", steps: []string{
			"Open the link to download root.cer, then open the file. Add it to the login keychain.",
			"In Keychain Access, open Homelab Root CA. " + check,
			"Under Trust, set \"When using this certificate\" to Always Trust.",
		}},
		{name: "iPhone and iPad", phone: true, steps: []string{
			"Scan the QR code with the camera and allow the download.",
			"Open Settings, Profile Downloaded, and install it. " + check,
			"Open Settings, General, About, Certificate Trust Settings, and turn on Homelab Root CA.",
		}},
	}
}

type certsTab struct {
	cur    int
	off    int
	detail int
	// qrShown: the selected phone's code is on the screen. The first scroll
	// down replaces it by a line (qrHidden), so it is never cut off.
	qrShown, qrHidden bool
}

// certRow is a setup step or a device.
type certRow struct {
	step *state.TLSStep
	dev  *device
}

func (m *model) certRows() []certRow {
	var rows []certRow
	for i := range m.tls.Steps {
		rows = append(rows, certRow{step: &m.tls.Steps[i]})
	}
	if len(rows) == 0 {
		return nil
	}
	ds := devices(&m.tls)
	for i := range ds {
		rows = append(rows, certRow{dev: &ds[i]})
	}
	return rows
}

func (m *model) stepCell(s *state.TLSStep) cell {
	switch {
	case s.Done == state.Yes:
		return cell{lvGood, "done"}
	case m.tlsSrc.loading && s.Done == state.Unknown:
		return cell{lvBusy, "checking"}
	case s.Done == state.Unknown:
		return cell{lvUnknown, "not checked"}
	case s.Waits:
		return cell{lvUnknown, "after the steps above"}
	}
	return cell{lvWarn, "to do"}
}

// nextStep: the first step that can be done now, or -1.
func (m *model) nextStep() int {
	for i := range m.tls.Steps {
		if m.stepCell(&m.tls.Steps[i]).l == lvWarn {
			return i
		}
	}
	return -1
}

func (t *certsTab) view(m *model, w, h int) []string {
	th := m.th
	var out []string
	say := func(l level, s string) { out = append(out, wrapIndent(th.glyph(l, m.frame)+" ", s, w)...) }
	next := m.nextStep()
	switch {
	case !m.configured():
		say(lvUnknown, "Not checked: no settings yet. Fill them in on the Settings tab.")
	case m.tlsSrc.loading && !m.tlsSrc.have:
		say(lvBusy, "Checking how far the setup is.")
	case m.tlsSrc.login != nil && !m.tlsSrc.loading:
		say(lvWarn, th.warn.Render(m.tlsSrc.login.Reason+" Press c to log in."))
	case m.tlsSrc.err != nil:
		say(lvBad, th.bad.Render("The check failed: "+errText(m.tlsSrc.err)+" Press r to try again."))
	case m.tls.RenewIntermediate:
		say(lvWarn, th.warn.Render("The intermediate certificate ends on "+m.tls.IntermediateExpires.Format("2 January 2006")+". Press i to renew it, then do the steps that are open again."))
	case next >= 0:
		say(lvWarn, "Next: "+m.tls.Steps[next].Title+". Press n to see what it would do.")
	default:
		say(lvGood, "HTTPS is on. Pick a device below to make it trust the services.")
	}
	out = append(out, "")
	rows := m.certRows()
	if len(rows) == 0 {
		return out
	}
	t.cur = min(t.cur, len(rows)-1)
	cols := []column{
		{title: "Setup, then your devices", min: 20, max: 40, flex: true},
		{title: "State", min: 8, max: 24, flex: true},
	}
	var trs [][]string
	n := 0
	for i, r := range rows {
		var name, st string
		if r.step != nil {
			n++
			name, st = fmt.Sprintf("%d. %s", n, r.step.Title), m.cellStr(m.stepCell(r.step))
		} else {
			name, st = "   "+r.dev.name, th.dim.Render("how to")
			if r.dev.phone {
				st = th.dim.Render("how to, QR code")
			}
		}
		if i == t.cur {
			name = th.sel.Render(name)
		}
		trs = append(trs, []string{name, st})
	}
	r := rows[t.cur]
	return m.master(out, cols, trs, t.cur, &t.off, func(dw, dh int) []string { return t.detailLines(m, r, dw, dh) }, &t.detail, w, h)
}

func (t *certsTab) detailLines(m *model, r certRow, w, h int) []string {
	th := m.th
	t.qrShown = false
	if r.step != nil {
		l := []string{th.title.Render(r.step.Title)}
		c := m.stepCell(r.step)
		l = append(l, wrapIndent(th.glyph(c.l, m.frame)+" ", r.step.Note, w)...)
		if h, ok := strings.CutPrefix(string(r.step.ID), state.TLSServicePrefix); ok {
			for _, s := range m.tls.Services {
				if s.Host == h {
					l = append(l, "", m.th.trunc(s.URL, w))
				}
			}
		}
		if c.l == lvWarn {
			l = append(l, "", th.dim.Render("Press enter to see what it would do."))
		}
		return l
	}
	return t.deviceLines(m, r.dev, w, h)
}

func (t *certsTab) deviceLines(m *model, d *device, w, h int) []string {
	th := m.th
	l := []string{th.title.Render(d.name)}
	if m.tls.Published != state.Yes {
		return append(l, wrapIndent(th.glyph(lvUnknown, 0)+" ", "The certificate is not on GitHub yet. Finish the setup steps first.", w)...)
	}
	if d.phone {
		// The code only where all of it is visible: not cut off by the
		// panel's last line, which says how to scroll, and not behind a window.
		switch q := m.qrLines(m.tls.CertURL); {
		case q == nil:
			l = append(l, th.dim.Render("This terminal can't show a QR code. Open the link instead."))
		case t.qrHidden, t.detail > 0, len(m.modals) > 0, width(q[0]) > w, len(l)+len(q) > h-1:
			l = append(l, th.accent.Render("Press enter to show the QR code."))
		default:
			l = append(l, q...)
			t.qrShown = true
		}
		l = append(l, "")
	}
	for i, s := range d.steps {
		l = append(l, wrapIndent(fmt.Sprintf("%d. ", i+1), s, w)...)
	}
	l = append(l, "")
	url := m.tls.CertURL
	if d.pem {
		url = m.tls.PEMURL
	}
	// Never cut: links and fingerprints have to be complete.
	l = append(l, th.dim.Render("Link"))
	l = append(l, hardWrap(url, w)...)
	l = append(l, th.dim.Render("SHA-256 fingerprint"))
	return append(l, hardWrap(m.tls.Fingerprint, w)...)
}

func hardWrap(s string, w int) []string {
	var out []string
	for w > 0 && len(s) > w {
		out, s = append(out, s[:w]), s[w:]
	}
	return append(out, s)
}

// qrLines draws text as a QR code, two rows of it per line. It is always
// dark on light, whatever the terminal's colours, because many cameras
// don't read the reverse. nil without colour or without block characters.
func (m *model) qrLines(text string) []string {
	if m.th.ascii || m.opts.NoColor {
		return nil
	}
	c, err := qr.Encode(text, qr.L)
	if err != nil {
		return nil
	}
	st := lipgloss.NewStyle().Foreground(lipgloss.Color("#000000")).Background(lipgloss.Color("#ffffff"))
	const quiet = 2
	var out []string
	for y := -quiet; y < c.Size+quiet; y += 2 {
		var b strings.Builder
		for x := -quiet; x < c.Size+quiet; x++ {
			switch top, bottom := c.Black(x, y), c.Black(x, y+1); {
			case top && bottom:
				b.WriteString("█")
			case top:
				b.WriteString("▀")
			case bottom:
				b.WriteString("▄")
			default:
				b.WriteString(" ")
			}
		}
		out = append(out, st.Render(b.String()))
	}
	return out
}

// qrModal is the code on its own. It takes the whole screen, without a
// frame, so that it fits a window of 80 by 24.
type qrModal struct{ name, url string }

func (q *qrModal) key(_ *model, k tea.KeyPressMsg) (bool, tea.Cmd) {
	switch k.String() {
	case "enter", "esc", "q", "space", "o":
		return true, nil
	}
	return false, nil
}

func (q *qrModal) view(m *model, w int) (string, []string, []hint) {
	l := m.qrLines(q.url)
	say := ""
	if l == nil {
		say = "This terminal can't show a QR code. Open this link instead:"
	} else {
		var need []string
		if n := len(l) + 2 - m.h; n > 0 {
			need = append(need, fmt.Sprintf("%d %s taller", n, plural(n, "line", "lines")))
		}
		if n := width(l[0]) - w; n > 0 {
			need = append(need, fmt.Sprintf("%d %s wider", n, plural(n, "column", "columns")))
		}
		if len(need) > 0 {
			say = "The window is too small for the QR code. Make it " + strings.Join(need, " and ") + ", or open this link:"
		}
	}
	if say != "" {
		l = append(wrapLines(say, w), hardWrap(q.url, w)...)
	}
	return "Root certificate for " + q.name, l, []hint{{"esc", "close"}}
}

// fullScreen: a line for the title, the code in the middle, a line for the
// key.
func (q *qrModal) fullScreen(m *model, w, h int) []string {
	title, body, hints := q.view(m, w)
	wide := 0
	for _, l := range body {
		wide = max(wide, width(l))
	}
	out := []string{m.th.title.Render(title)}
	for i := 0; i < (h-2-len(body))/2; i++ {
		out = append(out, "")
	}
	for _, l := range body {
		out = append(out, strings.Repeat(" ", (w-wide)/2)+l)
	}
	return append(m.th.block(out, w, h-1), m.footer(w, hints))
}

func (t *certsTab) hints(m *model) []hint {
	hs := []hint{{m.th.arrows(), "move"}}
	if m.tlsSrc.login != nil {
		hs = append(hs, hint{"c", "log in to " + nodeLabel(m.tlsSrc.login.Node)})
	}
	if m.nextStep() >= 0 {
		hs = append(hs, hint{"n", "next step"})
	}
	if rows := m.certRows(); t.cur < len(rows) {
		switch r := rows[t.cur]; {
		case r.step != nil && m.stepCell(r.step).l == lvWarn:
			hs = append(hs, hint{"enter", "do this step"})
		case r.dev != nil && r.dev.phone && m.tls.Published == state.Yes && m.qrLines(m.tls.CertURL) != nil:
			hs = append(hs, hint{"enter", "show the QR code"})
		}
	}
	if m.tls.Fingerprint != "" {
		hs = append(hs, hint{"i", "renew the intermediate"})
	}
	return append(hs, hint{"r", "refresh"})
}

func (t *certsTab) key(m *model, k tea.KeyPressMsg) tea.Cmd {
	rows := m.certRows()
	move := func(to int) tea.Cmd {
		t.cur, t.detail = max(0, min(to, len(rows)-1)), 0
		t.qrHidden = false
		return nil
	}
	switch k.String() {
	case "up":
		return move(t.cur - 1)
	case "down":
		return move(t.cur + 1)
	case "home":
		return move(0)
	case "end":
		return move(len(rows) - 1)
	case "pgdown":
		if t.qrShown {
			t.qrHidden = true
			return nil
		}
		t.detail += 5
		return nil
	case "pgup":
		if t.detail == 0 {
			t.qrHidden = false
		}
		t.detail = max(0, t.detail-5)
		return nil
	case "r":
		return m.refreshAll(true)
	case "c":
		if m.tlsSrc.login != nil {
			return m.connect(m.tlsSrc.login.Node)
		}
		return nil
	}
	tb, ok := m.b.(state.TLSBackend)
	if !ok || !m.configured() {
		return nil
	}
	switch k.String() {
	case "n":
		n := m.nextStep()
		if n < 0 {
			m.setFlash(lvUnknown, "No step can be done right now.")
			return nil
		}
		move(n)
		return t.do(m, tb, rows[n].step)
	case "i":
		if m.tls.Fingerprint == "" {
			return nil
		}
		return m.startPlan("Working out what renewing the intermediate certificate would do.", tb.PlanRenewIntermediate)
	case "enter":
		if t.cur >= len(rows) {
			return nil
		}
		r := rows[t.cur]
		if r.step != nil {
			return t.do(m, tb, r.step)
		}
		if r.dev.phone && m.tls.Published == state.Yes {
			m.pushModal(&qrModal{name: r.dev.name, url: m.tls.CertURL})
		}
	}
	return nil
}

func (t *certsTab) do(m *model, tb state.TLSBackend, s *state.TLSStep) tea.Cmd {
	switch c := m.stepCell(s); {
	case c.l == lvGood:
		m.setFlash(lvGood, "This step is done.")
		return nil
	case s.Waits:
		m.setFlash(lvWarn, "Do the steps above it first.")
		return nil
	}
	id := s.ID
	return m.startPlan("Working out what this step would do: "+s.Title+".", func(ctx context.Context) (state.Plan, error) { return tb.PlanTLS(ctx, id) })
}

func (m *model) certsBadge() (string, level, string, string) {
	const name = "Certs"
	if _, ok := m.b.(state.TLSBackend); !ok {
		return name, lvUnknown, "not available", ""
	}
	if !m.configured() {
		return name, lvUnknown, "no settings", ""
	}
	if m.tlsSrc.loading && !m.tlsSrc.have {
		return name, lvBusy, "checking", ""
	}
	if m.tlsSrc.login != nil {
		return name, lvWarn, "login needed", "!"
	}
	if m.tlsSrc.err != nil {
		return name, lvBad, "check failed", "!"
	}
	open := 0
	for i := range m.tls.Steps {
		if m.tls.Steps[i].Done != state.Yes {
			open++
		}
	}
	soon := false
	for _, s := range m.tls.Services {
		soon = soon || !s.Expires.IsZero() && time.Until(s.Expires) < 14*24*time.Hour
	}
	switch {
	case soon:
		return name, lvBad, "one ends soon", "!"
	case m.tls.RenewIntermediate:
		return name, lvWarn, "renewal due", "!"
	case open > 0:
		return name, lvWarn, fmt.Sprintf("%d %s to do", open, plural(open, "step", "steps")), itoa(open)
	case len(m.tls.Steps) == 0:
		return name, lvUnknown, "not checked", ""
	}
	return name, lvGood, "all set", ""
}
