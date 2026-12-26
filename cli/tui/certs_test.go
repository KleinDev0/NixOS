package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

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
	h.contains("The certificate is not on GitHub yet.")
	h.lacks(fakebackend.FakeCertURL)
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
	h.contains("Android", "1. Scan the QR code", "5. In Symfonium and Immich", "█")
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
	for i := 0; i < 7; i++ {
		h.press("down")
	}
	h.press("enter")
	h.contains("The window is too small for the QR code", fakebackend.FakeCertURL)
	h.press("esc")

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
