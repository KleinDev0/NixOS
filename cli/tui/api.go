package tui

// The Proxmox API: testing the connection from the Settings tab, pinning the
// certificate, and how the Hosts tab says which way the cluster was read.
// All of it only exists when the backend implements state.APIBackend.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/KleinDev0/NixOS/cli/state"
)

type apiProbeMsg struct {
	gen   int
	probe state.APIProbe
	err   error
}

// apiProbeModal tests the API with the settings as they are on screen,
// saved or not, and shows what the server presented.
type apiProbeModal struct {
	ab       state.APIBackend
	gen      int
	checking bool
	probe    state.APIProbe
	err      error
	// pin: the fingerprint the probe was made with (normalised), "" if none.
	pin string
	st  scrollText
}

func (pm *apiProbeModal) animating() bool { return pm.checking }

// normFP: a fingerprint as upper-case hex without separators, for
// comparing; "" when it isn't one.
func normFP(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	if i := strings.Index(s, "="); i >= 0 { // openssl's "sha256 Fingerprint="
		s = s[i+1:]
	}
	s = strings.NewReplacer(":", "", " ", "").Replace(s)
	if len(s) != 64 {
		return ""
	}
	for _, r := range s {
		if !strings.ContainsRune("0123456789ABCDEF", r) {
			return ""
		}
	}
	return s
}

func (pm *apiProbeModal) start(m *model) tea.Cmd {
	pm.gen++
	pm.checking = true
	pm.err = nil
	pm.st.off = 0
	s := cloneSettings(m.setTab.draft)
	pm.pin = normFP(s.APIFingerprint)
	gen, ab, ctx := pm.gen, pm.ab, m.ctx
	return func() tea.Msg {
		cctx, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
		p, err := ab.ProbeAPI(cctx, s)
		s.APITokenSecret = ""
		return apiProbeMsg{gen: gen, probe: p, err: err}
	}
}

func (pm *apiProbeModal) result(m *model, msg tea.Msg) (bool, tea.Cmd) {
	r, ok := msg.(apiProbeMsg)
	if !ok || r.gen != pm.gen {
		return false, nil
	}
	pm.checking = false
	pm.probe, pm.err = r.probe, r.err
	return true, nil
}

// mismatch: a fingerprint is pinned and the server presented another.
func (pm *apiProbeModal) mismatch() bool {
	return !pm.checking && pm.err == nil && pm.pin != "" && pm.probe.Fingerprint != "" && !pm.probe.Pinned &&
		normFP(pm.probe.Fingerprint) != pm.pin
}

// offerPin: nothing is pinned, the certificate is not trusted otherwise,
// and the server presented one: it may be pinned after comparing.
func (pm *apiProbeModal) offerPin() bool {
	return !pm.checking && pm.err == nil && pm.pin == "" && pm.probe.Fingerprint != "" && !pm.probe.Pinned && !pm.probe.SystemTrusted
}

func (pm *apiProbeModal) key(m *model, k tea.KeyPressMsg) (bool, tea.Cmd) {
	if pm.st.key(k) {
		return false, nil
	}
	switch k.String() {
	case "esc", "enter", "q":
		return true, nil
	case "t":
		if pm.checking {
			return false, nil
		}
		return false, pm.start(m)
	case "p":
		switch {
		case pm.offerPin():
			t := &m.setTab
			t.draft.APIFingerprint = pm.probe.Fingerprint
			delete(t.errs, state.FieldAPIFingerprint)
			t.markDirty(m)
			m.setFlash(lvWarn, "The fingerprint is pinned in the form, but not saved yet. Press s to save it.")
			return false, pm.start(m)
		case pm.mismatch():
			m.setFlash(lvWarn, "A changed certificate is not pinned with one key. Check it on the node, then edit the setting.")
		}
	}
	return false, nil
}

func fmtExpiry(t time.Time) (level, string) {
	if t.IsZero() {
		return lvUnknown, "not known"
	}
	d := time.Until(t)
	day := t.Format("2 January 2006")
	switch {
	case d < 0:
		return lvBad, day + ", which has passed: the certificate has expired"
	case d < 30*24*time.Hour:
		return lvWarn, fmt.Sprintf("%s, in %d %s", day, int(d.Hours()/24), plural(int(d.Hours()/24), "day", "days"))
	}
	return lvGood, day
}

// fpLines shows a fingerprint in equal groups of pairs that fit w (half of
// it per line, normally), so it is easy to compare by eye and never cut.
func fpLines(fp string, w int) []string {
	if len(fp) <= w {
		return []string{fp}
	}
	pairs := strings.Split(fp, ":")
	for n := len(pairs) / 2; n >= 1; n /= 2 {
		if n*3-1 > w && n > 1 {
			continue
		}
		var out []string
		for i := 0; i < len(pairs); i += n {
			out = append(out, strings.Join(pairs[i:min(i+n, len(pairs))], ":"))
		}
		return out
	}
	return wrapLines(fp, w)
}

func (pm *apiProbeModal) view(m *model, w int) (string, []string, []hint) {
	th := m.th
	title := "Testing the Proxmox API"
	if pm.checking {
		l := []string{th.mark(lvBusy, "Connecting to the API with the settings on screen.", m.frame), ""}
		for _, x := range wrapLines("Only the certificate is read until it passes the check. The token is sent only to a server whose certificate is pinned or trusted.", w) {
			l = append(l, th.dim.Render(x))
		}
		return title, l, []hint{{"esc", "close"}}
	}
	if pm.err != nil {
		return title, wrapIndent(th.glyph(lvBad, 0)+" ", "The test could not be run: "+errText(pm.err), w), []hint{{"t", "test again"}, {"esc", "close"}}
	}
	p := pm.probe
	var l []string
	lw := 13
	row := func(label string, value []string) {
		for i, v := range value {
			if i == 0 {
				l = append(l, th.fit(th.dim.Render(label), lw)+v)
			} else {
				l = append(l, strings.Repeat(" ", lw)+v)
			}
		}
	}
	rowText := func(label, text string) { row(label, wrapLines(text, w-lw)) }
	rowMark := func(label string, lv level, text string) {
		lines := wrapIndent(th.glyph(lv, 0)+" ", text, w-lw)
		row(label, lines)
	}
	if p.URL != "" {
		rowText("Address", p.URL)
	}
	if p.Fingerprint != "" {
		row("Presented", fpLines(p.Fingerprint, w-lw))
		if p.Subject != "" {
			rowText("Subject", p.Subject)
		}
		if p.Issuer != "" && p.Issuer != p.Subject {
			rowText("Issued by", p.Issuer)
		} else if p.Issuer != "" {
			rowText("Issued by", "itself (a self-signed certificate)")
		}
		lv, exp := fmtExpiry(p.NotAfter)
		rowMark("Valid until", lv, exp)
	}
	switch {
	case p.Fingerprint == "":
	case p.Pinned:
		rowMark("Certificate", lvGood, "matches the pinned fingerprint.")
	case pm.mismatch():
		rowMark("Certificate", lvBad, "does NOT match the pinned fingerprint.")
	case p.SystemTrusted:
		rowMark("Certificate", lvGood, "signed for this address by a certificate authority this machine trusts. No pin is needed.")
	default:
		rowMark("Certificate", lvWarn, "not trusted yet: no fingerprint is pinned, and no authority this machine trusts signed it.")
	}
	switch {
	case p.TokenOK:
		rowMark("Token", lvGood, "accepted, and it can read everything the cluster view needs.")
	case p.TokenChecked:
		rowMark("Token", lvBad, "sent, and the server did not accept it, or it lacks a privilege. See below.")
	case p.Fingerprint != "" && !p.Pinned && !p.SystemTrusted:
		rowMark("Token", lvUnknown, "not sent, because the certificate is not trusted.")
	case p.Fingerprint != "":
		rowMark("Token", lvUnknown, "not checked.")
	}

	if pm.mismatch() {
		l = append(l, "")
		l = append(l, wrapIndent(th.glyph(lvBad, 0)+" ", th.danger.Render("WARNING: the server presented a different certificate from the one you pinned."), w)...)
		row("Pinned", fpLines(fmtFP(pm.pin), w-lw))
		row("Presented", fpLines(p.Fingerprint, w-lw))
		l = append(l, "")
		l = append(l, wrapLines("Either the node's certificate was renewed, or something between this machine and the node is intercepting the connection. nixlxc sent nothing to it. Find out which before you trust it: read the node's own fingerprint as the API token instructions describe (press h on the Settings tab). Only if it matches the presented one, select the fingerprint setting, press enter, clear it with ctrl+u, type or paste the new fingerprint, and test again.", w)...)
	} else if p.Problem != "" && !pm.offerPin() {
		l = append(l, "")
		lv := lvWarn
		if p.TokenChecked && !p.TokenOK {
			lv = lvBad
		}
		if p.TokenOK {
			lv = lvUnknown
		}
		l = append(l, wrapIndent(th.glyph(lv, 0)+" ", p.Problem, w)...)
	}
	if p.TokenOK && p.Problem == "" {
		l = append(l, "")
		if m.setTab.dirty {
			l = append(l, wrapIndent(th.glyph(lvGood, 0)+" ", "Everything works. Press s on the Settings tab to save these settings, so the Hosts tab reads the cluster this way.", w)...)
		} else {
			l = append(l, wrapIndent(th.glyph(lvGood, 0)+" ", "Everything works with the saved settings.", w)...)
		}
	}
	if pm.offerPin() {
		l = append(l, "")
		l = append(l, wrapLines("Before you pin this fingerprint, compare it with the node's own. In the Proxmox web UI, open the node, then System, Certificates, and read the Fingerprint column. Or run this in the node's shell:", w)...)
		l = append(l, "")
		// One statement per line, so nothing is broken in the middle.
		for _, c := range []string{`f=/etc/pve/local/pveproxy-ssl.pem`, `[ -e "$f" ] || f=/etc/pve/local/pve-ssl.pem`, `openssl x509 -in "$f" -noout -fingerprint -sha256`} {
			l = append(l, "  "+th.accent.Render(c))
		}
		l = append(l, "")
		l = append(l, wrapLines("If they are the same, press p to pin it. It goes into the fingerprint setting and is tested again; press s afterwards to save it.", w)...)
	}
	hs := []hint{}
	if pm.offerPin() {
		hs = append(hs, hint{"p", "pin this fingerprint"})
	}
	hs = append(hs, hint{"t", "test again"}, hint{"esc", "close"})
	return title, pm.st.window(th, l, m.modalHeight()), hs
}

// fmtFP: AA:BB:... from 64 hex digits.
func fmtFP(hex string) string {
	var parts []string
	for i := 0; i+2 <= len(hex); i += 2 {
		parts = append(parts, hex[i:i+2])
	}
	return strings.Join(parts, ":")
}

// --- the Hosts tab --------------------------------------------------------------

// transportBadge: which way the cluster view was read, in a few words.
func (m *model) transportBadge() string {
	switch m.clusterTransport {
	case state.TransportAPI:
		return "read through the Proxmox API"
	case state.TransportSSH:
		return "read over SSH"
	}
	return ""
}

// clusterErrorLines: the banner for a failed cluster read. An API error is
// shown with its whole reason; a changed certificate loudly.
func (m *model) clusterErrorLines(w int) []string {
	th := m.th
	err := m.clusterSrc.err
	var ae *state.APIError
	if errors.As(err, &ae) {
		var l []string
		head := "The cluster could not be read through the Proxmox API, and nixlxc does not fall back to SSH for it."
		if m.clusterSrc.have {
			head = "Reading the cluster through the Proxmox API failed, so this is what it looked like before."
		}
		reason := ae.Reason
		switch ae.Kind {
		case state.APIFingerprintMismatch:
			if !strings.HasPrefix(reason, "WARNING") {
				head = "WARNING: " + head
			}
			l = append(l, wrapIndent(th.glyph(lvBad, 0)+" ", th.danger.Render(head), w)...)
			l = append(l, wrapIndent("  ", th.danger.Render(reason), w)...)
		case state.APIUntrusted, state.APIUnauthorized, state.APIForbidden:
			l = append(l, wrapIndent(th.glyph(lvBad, 0)+" ", th.bad.Render(head), w)...)
			l = append(l, wrapIndent("  ", reason+" Open the Settings tab (press 4), select an API setting and press t to test the connection; press h there for how to create the token.", w)...)
		default:
			l = append(l, wrapIndent(th.glyph(lvBad, 0)+" ", th.bad.Render(head), w)...)
			l = append(l, wrapIndent("  ", reason+" Press r to try again.", w)...)
		}
		return l
	}
	s := "The cluster could not be read: " + errText(err) + " Press r to try again."
	if m.clusterSrc.have {
		s = "Reading the cluster again failed, so this is what it looked like before: " + errText(err)
	}
	return wrapIndent(th.glyph(lvBad, 0)+" ", th.bad.Render(s), w)
}
