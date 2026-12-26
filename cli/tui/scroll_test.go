package tui

import (
	"context"
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"rsc.io/qr"

	"github.com/KleinDev0/NixOS/cli/state"
	"github.com/KleinDev0/NixOS/cli/tui/fakebackend"
)

// --- scrolling ----------------------------------------------------------------

// Every key pair that scrolls, on every screen that scrolls: down shows
// something else, and up goes back to where it was.
func TestScrollKeysEverywhere(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("a line of text\n", 80))
	tab := func(o fakebackend.Options, tab Tab, w int, prep ...string) func(*testing.T) *harness {
		return func(t *testing.T) *harness {
			h := newHarness(t, o, w, 24, Options{Tab: tab})
			h.press(prep...)
			return h
		}
	}
	window := func(md func(m *model) modal) func(*testing.T) *harness {
		return func(t *testing.T) *harness {
			h := newHarness(t, fakebackend.Options{}, 80, 24, Options{})
			h.m.pushModal(md(h.m))
			return h
		}
	}
	screens := map[string]func(*testing.T) *harness{
		"hosts": func(t *testing.T) *harness {
			h := newHarness(t, fakebackend.Options{}, 80, 24, Options{})
			hostIndex(t, h, "immich")
			return h
		},
		"hosts, wide": func(t *testing.T) *harness {
			h := newHarness(t, fakebackend.Options{}, 160, 16, Options{})
			hostIndex(t, h, "immich")
			return h
		},
		"secrets": tab(fakebackend.Options{Session: state.Editor}, TabSecrets, 80, "down", "down"),
		"nas":     tab(fakebackend.Options{}, TabNAS, 80),
		"settings": func(t *testing.T) *harness {
			h := newHarness(t, fakebackend.Options{}, 80, 24, Options{Tab: TabSettings})
			settingRow(t, h, state.FieldAPITokenID)
			return h
		},
		"certs": tab(fakebackend.Options{TLSDone: 7}, TabCerts, 80, "end"),
		"plan review": func(t *testing.T) *harness {
			h := newHarness(t, fakebackend.Options{}, 80, 24, Options{})
			p := state.Plan{Title: "Long", Run: func(context.Context, state.Progress) error { return nil }}
			for i := 0; i < 60; i++ {
				p.Steps = append(p.Steps, state.PlanStep{Target: "x", Action: fmt.Sprintf("Do thing %d", i)})
			}
			h.run(h.m.startPlan("x", func(context.Context) (state.Plan, error) { return p, nil }))
			h.settle()
			h.contains("Review the plan: Long")
			return h
		},
		"plan output": func(t *testing.T) *harness {
			h := newHarness(t, fakebackend.Options{}, 80, 24, Options{})
			h.run(h.m.startRun(state.Plan{Title: "Chatty", Run: func(_ context.Context, p state.Progress) error {
				for i := 0; i < 200; i++ {
					fmt.Fprintf(p.Output(), "output line %d\n", i)
				}
				return nil
			}}))
			h.settle()
			h.contains("Finished: Chatty", "output line 199")
			h.press("home")
			return h
		},
		"help":     tab(fakebackend.Options{}, TabHosts, 80, "?"),
		"message":  window(func(*model) modal { return &messageModal{title: "x", plain: true, text: numbered(60)} }),
		"API test": window(func(*model) modal { return &apiProbeModal{probe: state.APIProbe{Problem: long}} }),
		"token":    window(func(m *model) modal { mm := newTokenModal(m, state.Viewer, "", nil); mm.help = numbered(60); return mm }),
		"question": window(func(m *model) modal {
			return newAskModal(m, askReqMsg{q: state.Prompt{Title: "x", Help: numbered(60)}, reply: make(chan askAnswer, 1)})
		}),
	}
	for name, open := range screens {
		for _, keys := range [][2]string{{"shift+down", "shift+up"}, {"]", "["}, {"pgdown", "pgup"}} {
			t.Run(name+" "+keys[0], func(t *testing.T) {
				h := open(t)
				_, typing := h.m.topModal().(interface{ paste(string) })
				if typing && keys[0] == "]" {
					t.Skip("a text field takes it, see TestBracketsAreTyped")
				}
				before := h.screen()
				h.press(keys[0])
				if h.screen() == before {
					t.Fatalf("%s does not scroll:\n%s", keys[0], before)
				}
				h.press(keys[1])
				if h.screen() != before {
					t.Errorf("%s does not go back:\n%s\nwas:\n%s", keys[1], h.screen(), before)
				}
				h.checkGeometry()
			})
		}
	}
}

func numbered(n int) string {
	var l []string
	for i := 0; i < n; i++ {
		l = append(l, fmt.Sprintf("help line %d", i))
	}
	return strings.Join(l, "\n")
}

func TestBracketsAreTyped(t *testing.T) {
	h := newHarness(t, fakebackend.Options{Session: state.Editor}, 100, 30, Options{Tab: TabSettings})
	h.press("enter")
	h.typeText("[a]")
	if v := h.m.setTab.ti.Value(); !strings.HasSuffix(v, "[a]") {
		t.Errorf("a setting: %q", v)
	}
	h.press("esc")
	settingRow(t, h, state.FieldAPITokenSecret)
	h.press("enter")
	h.typeText("[a]")
	if v := h.m.setTab.si.value(); v != "[a]" {
		t.Errorf("a secret setting: %q", v)
	}
	h.press("esc")

	tm := newTokenModal(h.m, state.Viewer, "", nil)
	am := newAskModal(h.m, askReqMsg{reply: make(chan askAnswer, 1)})
	se := newSecretEntry(entryTarget{})
	im := &inputModal{}
	hm := newHostModal(state.HostSpec{})
	for name, f := range map[string]struct {
		md modal
		in *lineInput
	}{"token": {tm, &tm.in}, "question": {am, &am.in}, "secret": {se, &se.a}, "path": {im, &im.in}, "host": {hm, &hm.in[0]}} {
		h.m.modals = []modal{f.md}
		h.typeText("[a]")
		h.press("shift+down")
		if v := f.in.value(); v != "[a]" {
			t.Errorf("%s: %q", name, v)
		}
	}
}

// The texts name the new keys, in full on the narrowest panel, with words
// for the arrows in ASCII.
func TestScrollHints(t *testing.T) {
	for _, ascii := range []bool{false, true} {
		down, both, up := "shift+↓ or ] scrolls down", "shift+↑↓ or [ ] scrolls", "shift+↑ or [ scrolls back up"
		if ascii {
			down, both, up = "shift+down or ] scrolls down", "shift+up/down or [ ] scrolls", "shift+up or [ scrolls back up"
		}
		th := newTheme(ascii, true, true)
		lines := strings.Split(numbered(99), "\n")
		for off, want := range map[int]string{0: down, 5: both, 95: up} {
			got := scrollDetail(th, lines, &off, 10)
			if last := got[len(got)-1]; !strings.Contains(last, want) || width(last) > 44 {
				t.Errorf("%q, %d wide, want %q", last, width(last), want)
			}
		}
		h := newHarness(t, fakebackend.Options{}, 80, 60, Options{ASCII: ascii})
		h.press("?")
		h.contains(th.scrollKeys()+" ", "[ and ], or pgup and pgdn")
		h.checkGeometry()
	}
}

// --- the QR code ----------------------------------------------------------------

// cells: the screen's characters, without colours.
func cells(h *harness) [][]rune {
	var out [][]rune
	for _, l := range strings.Split(h.m.render(), "\n") {
		out = append(out, []rune(ansi.Strip(l)))
	}
	return out
}

// countCodes looks for the link's code on the screen, module by module and
// with its light border, and says how many complete ones there are. Any part
// of a code outside a complete one is an error.
func countCodes(h *harness) (n int) {
	h.t.Helper()
	c, err := qr.Encode(fakebackend.FakeCertURL, qr.L)
	if err != nil {
		h.t.Fatal(err)
	}
	const quiet = 2
	side := c.Size + 2*quiet
	rows := (side + 1) / 2
	grid := cells(h)
	raw := strings.Split(h.m.render(), "\n")
	blocks := 0
	for _, l := range grid {
		blocks += strings.Count(string(l), "█") + strings.Count(string(l), "▀") + strings.Count(string(l), "▄")
	}
	dark := func(r rune) (top, bottom, ok bool) {
		switch r {
		case '█':
			return true, true, true
		case '▀':
			return true, false, true
		case '▄':
			return false, true, true
		case ' ':
			return false, false, true
		}
		return false, false, false
	}
	at := func(y0, x0 int) (used int, ok bool) {
		for r := 0; r < rows; r++ {
			for x := 0; x < side; x++ {
				ch := grid[y0+r][x0+x]
				top, bottom, ok := dark(ch)
				if !ok || top != c.Black(x-quiet, 2*r-quiet) || bottom != c.Black(x-quiet, 2*r+1-quiet) {
					return 0, false
				}
				if ch != ' ' {
					used++
				}
			}
		}
		return used, true
	}
	for y := 0; y+rows <= len(grid); y++ {
		for x := 0; x+side <= len(grid[y]); x++ {
			used, ok := at(y, x)
			if !ok {
				continue
			}
			n++
			blocks -= used
			// Fixed colours on every row, border included.
			for r := y; r < y+rows; r++ {
				if !strings.Contains(raw[r], "38;2;0;0;0") || !strings.Contains(raw[r], "48;2;255;255;255") {
					h.t.Errorf("row %d of the code is not black on white: %q", r-y, raw[r])
				}
			}
		}
	}
	if blocks != 0 {
		h.t.Errorf("part of a code is on the screen:\n%s", h.screen())
	}
	return n
}

const qrLine = "Press enter to show the QR code."

func phone(t *testing.T, h *harness, name string) {
	t.Helper()
	for i, r := range h.m.certRows() {
		if r.dev != nil && r.dev.name == name {
			h.m.certs = certsTab{cur: i}
			return
		}
	}
	t.Fatalf("no device %s", name)
}

func TestQRCodeInPanelAndFullScreen(t *testing.T) {
	for _, size := range []struct {
		w, h    int
		inPanel bool
	}{{80, 24, false}, {100, 28, false}, {130, 40, true}, {200, 50, true}} {
		for _, name := range []string{"Android", "iPhone and iPad"} {
			t.Run(fmt.Sprintf("%dx%d %s", size.w, size.h, name), func(t *testing.T) {
				h := newHarness(t, fakebackend.Options{TLSDone: 7}, size.w, size.h, Options{Tab: TabCerts})
				phone(t, h, name)
				if n := countCodes(h); (n == 1) != size.inPanel {
					t.Fatalf("%d codes in the panel:\n%s", n, h.screen())
				}
				// The code or the line is first, before the steps.
				s := h.screen()
				if size.inPanel {
					h.lacks(qrLine)
					if strings.Index(s, "▀") > strings.Index(s, "1. Scan the QR code") {
						t.Error("the code is not above the steps")
					}
				} else if i := strings.Index(s, qrLine); i < 0 || i > strings.Index(s, "1. Scan the QR code") {
					t.Errorf("no line above the steps:\n%s", s)
				}
				h.checkGeometry()
				// Behind a window it would be partly covered.
				h.press("?")
				if n := countCodes(h); n != 0 {
					t.Error("a code behind the help window")
				}
				h.press("esc")
				// Scrolling never cuts it, reaches the end, and comes back.
				for i := 0; i < 12; i++ {
					h.press("shift+down")
					countCodes(h)
				}
				h.contains(fakebackend.FakeRootFP[len(fakebackend.FakeRootFP)-8:])
				for i := 0; i < 12; i++ {
					h.press("shift+up")
					countCodes(h)
				}
				if h.screen() != s {
					t.Errorf("not back at the start:\n%s", h.screen())
				}
				// On its own, whatever the size.
				h.press("enter")
				if n := countCodes(h); n != 1 {
					t.Fatalf("%d codes on the whole screen:\n%s", n, h.screen())
				}
				h.contains("Root certificate for "+name, "esc close")
				h.lacks("│", "┌", "Setup, then your devices")
				h.checkGeometry()
				h.press("esc")
				if h.screen() != s {
					t.Error("closing it does not go back")
				}
			})
		}
	}
}

// No size shows part of a code, also when the window changes while the panel
// is scrolled.
func TestQRCodeIsNeverCut(t *testing.T) {
	h := newHarness(t, fakebackend.Options{TLSDone: 7}, 80, 24, Options{Tab: TabCerts})
	phone(t, h, "Android")
	for _, full := range []bool{false, true} {
		if full {
			h.press("enter")
		}
		for _, w := range []int{20, 36, 37, 38, 80, 119, 120, 121, 160} {
			for ht := 6; ht < 64; ht++ {
				h.m.certs.detail = (ht * 5) % 15
				h.m.certs.qrHidden = false
				h.update(tea.WindowSizeMsg{Width: w, Height: ht})
				n := countCodes(h)
				if fits := w >= 37 && ht >= 21; full && (n == 1) != fits {
					t.Errorf("%dx%d: %d codes", w, ht, n)
				}
				h.checkGeometry()
			}
		}
	}
}

func TestQRCodeWindowTooSmall(t *testing.T) {
	h := newHarness(t, fakebackend.Options{TLSDone: 7}, 80, 24, Options{Tab: TabCerts})
	phone(t, h, "Android")
	h.press("enter")
	for _, c := range []struct {
		w, h int
		want string
	}{
		{80, 20, "Make it 1 line taller, or"},
		{80, 15, "Make it 6 lines taller, or"},
		{36, 24, "Make it 1 column wider, or"},
		{30, 18, "Make it 3 lines taller and 7 columns wider, or"},
	} {
		h.update(tea.WindowSizeMsg{Width: c.w, Height: c.h})
		s := strings.Join(strings.Fields(h.screen()), " ")
		if !strings.Contains(s, c.want) || !strings.Contains(strings.ReplaceAll(s, " ", ""), fakebackend.FakeCertURL) {
			t.Errorf("%dx%d:\n%s", c.w, c.h, h.screen())
		}
	}
}
