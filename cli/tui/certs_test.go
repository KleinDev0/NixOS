package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/KleinDev0/NixOS/cli/state"
	"github.com/KleinDev0/NixOS/cli/tui/fakebackend"
)

func TestCertsSetup(t *testing.T) {
	h := newHarness(t, fakebackend.Options{}, 130, 40, Options{Tab: TabCerts})
	h.contains("1. Create the certificate network", "7. Turn on HTTPS for music", "Next: Create the certificate network", "after the steps above", "7 steps to do")
	// A later step has to wait.
	h.press("down", "enter")
	h.contains("Do the steps above it first.")
	if c := h.calls("PlanTLS"); len(c) != 0 {
		t.Fatalf("planned a step out of order: %v", c)
	}
	h.press("n")
	h.settle()
	h.contains("Do the step network")
	if c := h.calls("PlanTLS"); len(c) != 1 || c[0] != "PlanTLS network" {
		t.Fatalf("calls: %v", c)
	}
	// No device can get the certificate yet.
	h = newHarness(t, fakebackend.Options{TLSDone: 2}, 130, 40, Options{Tab: TabCerts})
	h.press("end")
	h.contains("The certificate is not published yet.")
	h.lacks(fakebackend.FakeCertURL)
}

// The CA's key can't be typed in: the Secrets tab leads to the step that
// makes it.
func TestCertsTabMakesTheKey(t *testing.T) {
	row := func(h *harness, name string) {
		t.Helper()
		for i, r := range h.m.secRows() {
			if r.field >= 0 && h.m.items[r.item].Fields[r.field].Name == name {
				h.m.secrets.cur = i
				return
			}
		}
		t.Fatalf("no field %s", name)
	}
	h := newHarness(t, fakebackend.Options{Session: state.Editor, CAKey: true}, 130, 50, Options{Tab: TabSecrets})
	row(h, "CA_KEY")
	h.contains("No value. The Certs tab makes it.", "It has to match a certificate", "e go to the Certs tab")
	h.lacks("can generate a random value", "change this field")
	// On the field, and on the row of its item.
	for _, k := range []string{"e", "enter"} {
		for up := 0; up < 2; up++ {
			h.m.tab = TabSecrets
			row(h, "CA_KEY")
			h.m.secrets.cur -= up
			h.m.certs.cur = 0
			h.press(k)
			if h.m.tab != TabCerts || h.m.certs.cur != 1 || len(h.m.modals) != 0 {
				t.Fatalf("%s: tab %v, row %d, %d windows", k, h.m.tab, h.m.certs.cur, len(h.m.modals))
			}
			h.contains("CA_KEY has to match a certificate. Step 2 makes both.")
			h.checkGeometry()
		}
	}
	// f goes past it, and does not count it as something to type.
	h.press("2", "home", "f")
	h.contains("Set SECRET_KEY")
	h.press("ctrl+g")
	h.contains("SECRET_KEY is saved in Proton Pass. 2 still missing")
	h.press("f", "ctrl+g", "f", "ctrl+g")
	h.contains("Only CA_KEY is missing. The Certs tab makes it: press 5.")
	h.press("home", "f")
	h.contains("Only CA_KEY is missing. The Certs tab makes it: press 5.")
	if len(h.m.modals) != 0 {
		t.Fatal("f asked for the key")
	}
	for _, c := range h.calls("SaveSecret") {
		if strings.Contains(c, "CA_KEY") {
			t.Errorf("a value was saved: %s", c)
		}
	}

	// Once it is made, the way to another one is to renew.
	h = newHarness(t, fakebackend.Options{Session: state.Editor, CAKey: true, TLSDone: 2}, 130, 50, Options{Tab: TabSecrets})
	row(h, "CA_KEY")
	h.contains("It has a value")
	h.press("e")
	h.contains("CA_KEY has to match a certificate. To replace both, press i.")
}

func TestCertsDevices(t *testing.T) {
	h := newHarness(t, fakebackend.Options{TLSDone: 7}, 140, 60, Options{Tab: TabCerts})
	h.contains("HTTPS is on.", "all set")
	flat := func() string { // the panel beside the table, its lines joined
		var b strings.Builder
		for _, l := range strings.Split(ansi.Strip(h.m.render()), "\n") {
			b.WriteString(strings.TrimSpace(l))
		}
		return strings.ReplaceAll(b.String(), " ", "")
	}
	for i := 0; i < 7; i++ {
		h.press("down")
	}
	h.contains("Android", "1. Scan the QR code", "9. In Symfonium and Immich", "█")
	// The mistakes that are easy to make on Android.
	for _, want := range []string{
		`Tap "CA certificate", not "VPN & app user certificate" or "Wi-Fi certificate"`, "That is expected.",
		"under Trusted credentials, User, Homelab Root CA must be listed", "Close the browser fully", "https:// in front",
		"Homelab Intermediate CA as the issuer", "each one on the phone has its own certificates",
	} {
		if !strings.Contains(strings.Join(devices(&h.m.tls)[0].steps, "\n"), want) {
			t.Errorf("the Android steps don't say %q", want)
		}
	}
	for _, d := range []string{"Android", "Windows", "NixOS", "Other Linux", "Firefox", "Mac", "iPhone and iPad"} {
		h.contains(d, "1. ", "SHA-256 fingerprint")
		if s := flat(); !strings.Contains(s, fakebackend.FakeRootFP[len(fakebackend.FakeRootFP)-8:]) {
			t.Errorf("%s: the fingerprint is cut off", d)
		}
		h.press("down")
	}
	h.checkGeometry()
}

func TestQRCode(t *testing.T) {
	h := newHarness(t, fakebackend.Options{TLSDone: 7}, 80, 24, Options{Tab: TabCerts})
	q := h.m.qrLines(fakebackend.FakeCertURL)
	if len(q) == 0 {
		t.Fatal("no QR code")
	}
	w := width(q[0])
	for i, l := range q {
		if width(l) != w {
			t.Fatalf("line %d is %d wide, not %d", i, width(l), w)
		}
		if !strings.Contains(l, "\x1b[") {
			t.Fatalf("line %d has no colours of its own", i)
		}
	}
	// A light border all around, then the corner square: seven dark across.
	if s := ansi.Strip(q[0]); strings.TrimSpace(s) != "" {
		t.Errorf("no light border on top: %q", s)
	}
	if s := []rune(ansi.Strip(q[1])); string(s[:2]) != "  " || string(s[2:9]) != "█▀▀▀▀▀█" {
		t.Errorf("the corner is wrong: %q", string(s[:12]))
	}
	for _, o := range []Options{{ASCII: true}, {NoColor: true}} {
		o.Tab = TabCerts
		h := newHarness(t, fakebackend.Options{TLSDone: 7}, 130, 50, o)
		if h.m.qrLines("x") != nil {
			t.Error("a QR code without colour or blocks can't be read")
		}
	}
}
