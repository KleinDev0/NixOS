package tui

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/KleinDev0/NixOS/cli/state"
	"github.com/KleinDev0/NixOS/cli/tui/fakebackend"
)

// harness drives the model the way the Bubble Tea program would: messages
// in, commands run on goroutines, their messages fed back. Every rendered
// frame is kept so tests can check that something never appeared.
type harness struct {
	t        *testing.T
	m        *model
	b        *fakebackend.Fake
	msgs     chan tea.Msg
	inflight atomic.Int32
	frames   []string
	quit     bool
	// execs records commands handed to the terminal.
	execs []tea.ExecCommand
}

func newHarness(t *testing.T, fo fakebackend.Options, w, h int, o Options) *harness {
	t.Helper()
	b := fakebackend.New(fo)
	return newHarnessWith(t, b, b, w, h, o)
}

// newHarnessWith drives the model against ui, which may hide parts of the
// fake (for example the API side).
func newHarnessWith(t *testing.T, b *fakebackend.Fake, ui state.Backend, w, h int, o Options) *harness {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	hs := &harness{t: t, b: b, msgs: make(chan tea.Msg, 4096)}
	m := newModel(ctx, ui, o)
	m.noTick = true
	m.send = func(msg tea.Msg) { hs.msgs <- msg }
	br := &bridge{send: m.send, done: ctx.Done()}
	m.frontend = br
	b.Attach(br)
	m.execFn = func(c tea.ExecCommand, fn tea.ExecCallback) tea.Cmd {
		hs.execs = append(hs.execs, c)
		// The real program runs the command on the terminal; here it
		// simply "succeeds".
		return func() tea.Msg { return fn(nil) }
	}
	hs.m = m
	hs.update(tea.WindowSizeMsg{Width: w, Height: h})
	hs.run(m.Init())
	hs.settle()
	return hs
}

func (h *harness) run(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	h.inflight.Add(1)
	go func() {
		defer h.inflight.Add(-1)
		if msg := cmd(); msg != nil {
			h.msgs <- msg
		}
	}()
}

func (h *harness) update(msg tea.Msg) {
	switch msg := msg.(type) {
	case tea.BatchMsg:
		for _, c := range msg {
			h.run(c)
		}
		return
	case tea.QuitMsg:
		h.quit = true
		return
	}
	_, cmd := h.m.Update(msg)
	h.frames = append(h.frames, h.m.render())
	h.run(cmd)
}

// settle processes messages until nothing is in flight, or nothing has
// happened for a while (a command is waiting on the user).
func (h *harness) settle() {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case msg := <-h.msgs:
			h.update(msg)
			continue
		default:
		}
		if h.inflight.Load() == 0 {
			// one last look: a goroutine may have sent just before
			// finishing.
			select {
			case msg := <-h.msgs:
				h.update(msg)
				continue
			case <-time.After(5 * time.Millisecond):
			}
			if h.inflight.Load() == 0 && len(h.msgs) == 0 {
				return
			}
			continue
		}
		select {
		case msg := <-h.msgs:
			h.update(msg)
		case <-time.After(300 * time.Millisecond):
			return // something is blocked waiting for the user
		}
	}
	h.t.Fatalf("the model did not settle")
}

func keyMsg(k string) tea.KeyPressMsg {
	named := map[string]rune{
		"enter": tea.KeyEnter, "esc": tea.KeyEscape, "up": tea.KeyUp, "down": tea.KeyDown,
		"tab": tea.KeyTab, "backspace": tea.KeyBackspace, "pgdown": tea.KeyPgDown, "pgup": tea.KeyPgUp,
		"home": tea.KeyHome, "end": tea.KeyEnd,
	}
	if r, ok := named[k]; ok {
		return tea.KeyPressMsg{Code: r}
	}
	if k == "space" {
		return tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}
	}
	if s, ok := strings.CutPrefix(k, "shift+"); ok {
		return tea.KeyPressMsg{Code: named[s], Mod: tea.ModShift}
	}
	if strings.HasPrefix(k, "ctrl+") {
		return tea.KeyPressMsg{Code: rune(k[5]), Mod: tea.ModCtrl}
	}
	r := []rune(k)[0]
	return tea.KeyPressMsg{Code: r, Text: k}
}

// press sends keys one at a time, settling after each.
func (h *harness) press(keys ...string) {
	h.t.Helper()
	for _, k := range keys {
		h.update(keyMsg(k))
		h.settle()
	}
}

// typeText types each character as its own key press.
func (h *harness) typeText(s string) {
	for _, r := range s {
		h.update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	h.settle()
}

func (h *harness) screen() string {
	return ansi.Strip(h.m.render())
}

func (h *harness) contains(want ...string) {
	h.t.Helper()
	s := h.screen()
	for _, w := range want {
		if !strings.Contains(s, w) {
			h.t.Errorf("the screen does not contain %q:\n%s", w, s)
			return
		}
	}
}

func (h *harness) lacks(unwanted ...string) {
	h.t.Helper()
	s := h.screen()
	for _, w := range unwanted {
		if strings.Contains(s, w) {
			h.t.Errorf("the screen contains %q but should not:\n%s", w, s)
		}
	}
}

// checkGeometry: exactly h lines, none wider than w.
func (h *harness) checkGeometry() {
	h.t.Helper()
	lines := strings.Split(h.m.render(), "\n")
	if len(lines) != h.m.h {
		h.t.Errorf("the frame has %d lines, want %d", len(lines), h.m.h)
	}
	for i, l := range lines {
		if w := ansi.StringWidth(l); w > h.m.w {
			h.t.Errorf("line %d is %d cells wide, more than %d: %q", i+1, w, h.m.w, ansi.Strip(l))
		}
	}
}

func hostIndex(t *testing.T, h *harness, name string) {
	t.Helper()
	for i, hs := range h.m.inv.Hosts {
		if hs.Name == name {
			h.m.tab = TabHosts
			h.m.hosts.cur = i
			return
		}
	}
	t.Fatalf("no host %s", name)
}

// --- tests --------------------------------------------------------------------

func TestTabBadges(t *testing.T) {
	h := newHarness(t, fakebackend.Options{}, 160, 40, Options{})
	bar := ansi.Strip(strings.Split(h.m.render(), "\n")[0])
	for _, want := range []string{
		"1 Hosts ✗ 3 with problems, 2 not deployed",
		"2 Secrets · not checked",
		"3 NAS ✗ 4 broken, 2 need attention",
		"4 Settings ! 1 unused path",
	} {
		if !strings.Contains(bar, want) {
			t.Errorf("tab bar %q lacks %q", bar, want)
		}
	}
	// At 80 columns the badges shrink but keep their symbols.
	h.update(tea.WindowSizeMsg{Width: 80, Height: 24})
	bar = ansi.Strip(strings.Split(h.m.render(), "\n")[0])
	for _, want := range []string{"Hosts ✗", "Secrets ·", "NAS ✗", "Settings !"} {
		if !strings.Contains(bar, want) {
			t.Errorf("narrow tab bar %q lacks %q", bar, want)
		}
	}
}

func TestHostsTable(t *testing.T) {
	h := newHarness(t, fakebackend.Options{}, 80, 24, Options{})
	h.contains(
		"Nodes ✓ pve1 (entry)", "✗ pve3 offline",
		"gitea", "! not deployed",
		"immich", "✓ running", "110", "✓ joined", "✓ 1 of 1",
		"music", "! stopped", "· stopped", "✗ 0 of 1",
		"nextcloud", "✗ conflict",
		"vaultwarden", "✗ not joined",
		"· not checked",
	)
	h.checkGeometry()
	// The details follow the cursor.
	hostIndex(t, h, "music")
	h.contains("112 on pve1, stopped")
	h.press("pgdown")
	h.contains("not on the container yet")
}

func TestHostsWide(t *testing.T) {
	h := newHarness(t, fakebackend.Options{}, 140, 40, Options{})
	hostIndex(t, h, "jellyfin")
	h.contains("jellyfin", "111 on pve2, running", "media at /mnt/media (read only): attached.")
	h.checkGeometry()
}

func TestSecretsBeforeAndAfterCheck(t *testing.T) {
	h := newHarness(t, fakebackend.Options{}, 100, 50, Options{Tab: TabSecrets})
	h.contains("Not checked yet. Press c to log in", "· not checked", "AUTHKEY")
	h.lacks("✓ present", "✗ missing")

	h.press("c")
	h.contains("Log in to Proton Pass", "Open the link it prints", "extra password", "t use an access token")
	h.press("t")
	h.contains("Proton Pass viewer token", "pass-cli access-token create --vault Homelab --role viewer")
	if h.m.audit.have {
		t.Fatal("the audit ran before a token was given")
	}
	h.typeText("tok-viewer-0123456789")
	h.press("enter")
	h.contains("✓ present", "✗ missing", "! placeholder value", "! not hidden", "! cannot tell",
		"! not used by the template", "✗ the item does not exist", "! 2 items share this title",
		"Checked 12 fields")
	for i, f := range h.frames {
		if strings.Contains(f, "tok-viewer") {
			t.Fatalf("frame %d shows the token", i)
		}
	}
	h.checkGeometry()
}

func TestNASMatrix(t *testing.T) {
	h := newHarness(t, fakebackend.Options{}, 160, 40, Options{Tab: TabNAS})
	h.contains(
		"Data source", "Export on the NAS", "pve1", "pve2", "pve3", "Containers",
		"✓ exported", "✗ not exported", "· unknown",
		"✗ no unit", "! old unit", "! wrong source", "✗ unmounted", "! login", "· offline",
		"pve2: login needed, press c.",
		"✓ vaultwarden", "✗ music",
	)
	h.checkGeometry()
	// Narrow: glyphs only in the node columns, words in the details.
	h.update(tea.WindowSizeMsg{Width: 80, Height: 24})
	h.contains("On the NAS", "On pve1", "On pve2")
	h.press("pgdown")
	h.contains("On pve3")
	h.checkGeometry()
}

func TestNASLoginFlow(t *testing.T) {
	h := newHarness(t, fakebackend.Options{}, 120, 40, Options{Tab: TabNAS})
	h.contains("pve2: login needed, press c.")
	h.press("c")
	h.contains("ssh needs to ask you something", "never sees or stores it",
		"/root/.ssh/authorized_keys", "takes over this terminal")
	if len(h.execs) != 0 {
		t.Fatal("the terminal was handed over before the user pressed enter")
	}
	h.press("enter")
	if len(h.execs) != 1 {
		t.Fatalf("handed the terminal over %d times, want once", len(h.execs))
	}
	h.contains("Logged in to pve2")
	h.lacks("login needed")
	h.press("down", "down")
	h.contains("the .nas marker is missing")
}

func TestEntryLoginNeeded(t *testing.T) {
	h := newHarness(t, fakebackend.Options{EntryNeedsLogin: true}, 80, 24, Options{})
	h.contains("pve1 asks for root's password", "Press c to log in", "c log in to pve1")
	bar := ansi.Strip(strings.Split(h.m.render(), "\n")[0])
	if !strings.Contains(bar, "Hosts !") {
		t.Errorf("the Hosts badge does not show the login: %q", bar)
	}
	h.press("c")
	h.contains("ssh needs to ask you something")
	h.press("esc")
	// Cancelled: nothing changed.
	h.contains("Press c to log in")
	h.press("c", "enter")
	h.contains("✓ running", "Nodes ✓ pve1 (entry)")
	h.checkGeometry()
}

func TestPlanWithBlockers(t *testing.T) {
	h := newHarness(t, fakebackend.Options{}, 100, 30, Options{})
	hostIndex(t, h, "music")
	h.press("s")
	if h.m.screen != screenReview {
		t.Fatal("not on the review screen")
	}
	h.contains("Review the plan: Send the secrets to music again", "This plan cannot run", "music is stopped", "esc go back")
	h.lacks("y accept")
	h.press("y")
	if h.m.screen != screenReview || h.m.run != nil {
		t.Fatal("y ran a plan with blockers")
	}
	h.press("esc")
	if h.m.screen != screenDashboard {
		t.Fatal("esc did not go back")
	}
	h.contains("Plan not run. Nothing was changed.")
}

func TestDestructiveAndWarnings(t *testing.T) {
	h := newHarness(t, fakebackend.Options{Session: state.Viewer}, 100, 40, Options{})
	hostIndex(t, h, "immich")
	h.press("j")
	h.contains("Join immich to the tailnet again", "DESTRUCTIVE", "Log out of the tailnet and discard the node key",
		"1 step deletes or replaces something that cannot be brought back", "Warnings:", "y accept and run")
}

func TestTokenGatesRun(t *testing.T) {
	h := newHarness(t, fakebackend.Options{}, 100, 30, Options{})
	hostIndex(t, h, "immich")
	h.press("s")
	h.contains("y accept and run")
	h.press("y")
	if h.m.run != nil {
		t.Fatal("the plan started without a session")
	}
	h.press("t")
	h.contains("Proton Pass viewer token", "--role viewer")
	h.typeText("bad-token")
	h.press("enter")
	h.contains("Proton Pass did not accept the token")
	if h.m.run != nil {
		t.Fatal("the plan started after a rejected token")
	}
	h.typeText("good-token")
	h.press("enter")
	if h.m.run == nil {
		t.Fatal("the plan did not start after logging in")
	}
	h.contains("Finished: Send the secrets to immich again", "✓ Render the secret files", "✓ Restart the services", "Done.")
	for i, f := range h.frames {
		if strings.Contains(f, "good-token") || strings.Contains(f, "bad-token") {
			t.Fatalf("frame %d shows the token", i)
		}
	}
	h.press("enter")
	if h.m.screen != screenDashboard {
		t.Fatal("enter did not return to the dashboard")
	}
}

func TestRunFails(t *testing.T) {
	h := newHarness(t, fakebackend.Options{Session: state.Viewer}, 100, 30, Options{})
	hostIndex(t, h, "gitea")
	h.press("d")
	h.contains("Choose the node", "pve1 (the entry node)", "pve3 (offline, cannot be chosen)")
	h.press("enter")
	h.contains("Review the plan: Deploy gitea on pve1")
	h.press("y")
	h.contains("Failed: Deploy gitea on pve1", "✗ Rebuild NixOS in gitea", "Failed during", "ROOT_URL is not set", "exited with status 1")
	h.checkGeometry()
	// The output can be scrolled back.
	h.press("home")
	if h.m.run.follow {
		t.Error("scrolling back did not stop following the output")
	}
	h.contains("scrolled back")
	h.press("end")
	h.contains("following the end")
	h.press("esc")
	h.contains("gitea")
}

func TestRunCancel(t *testing.T) {
	h := newHarness(t, fakebackend.Options{Session: state.Viewer}, 100, 30, Options{})
	// A slow plan, so it is still running when ctrl+c arrives.
	h.run(h.m.startRun(state.Plan{Title: "Slow", Run: func(ctx context.Context, p state.Progress) error {
		p.Step("Wait")
		<-ctx.Done()
		return state.ErrCancelled
	}}))
	h.settle()
	h.contains("Running: Slow")
	h.press("ctrl+c")
	h.contains("Stop the running plan?")
	h.press("n")
	h.contains("Running: Slow")
	h.press("ctrl+c", "y")
	h.contains("Stopped: Slow", "Stopped before the end")
}

func TestAskDuringRunIsHidden(t *testing.T) {
	h := newHarness(t, fakebackend.Options{Session: state.Viewer}, 100, 30, Options{})
	hostIndex(t, h, "paperless")
	h.press("d", "enter")
	h.contains("Warnings:", "The NAS does not export /mnt/tank/apps/documents")
	h.press("y")
	h.contains("Console password for paperless", "leave it empty to keep console login disabled", "Answer (hidden)")
	h.typeText("Console-Pa55word")
	h.press("enter")
	h.contains("Finished: Deploy paperless on pve1", "A console password is set.")
	for i, f := range h.frames {
		if strings.Contains(f, "Console-Pa55word") {
			t.Fatalf("frame %d shows the answer", i)
		}
	}
}

// checkHidden: s was never drawn, nor recorded in the call log.
func (h *harness) checkHidden(s string) {
	h.t.Helper()
	for i, f := range h.frames {
		if strings.Contains(f, s) {
			h.t.Fatalf("frame %d shows %q", i, s)
		}
	}
	for _, c := range h.b.CallLog() {
		if strings.Contains(c, s) {
			h.t.Fatalf("a call log line holds the secret: %q", c)
		}
	}
}

func (h *harness) calls(prefix string) (out []string) {
	for _, c := range h.b.CallLog() {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

// One browser login does everything: check, then save values, without a
// second login.
func TestBrowserLoginThenSave(t *testing.T) {
	h := newHarness(t, fakebackend.Options{}, 100, 30, Options{Tab: TabSecrets})
	h.b.LoginErr = state.ErrCancelled
	h.press("c", "enter")
	h.contains("Login cancelled. Press enter to try again.")
	h.b.LoginErr = errors.New("pass-cli login did not finish (exit status 1)")
	h.press("enter")
	h.contains("Not logged in: pass-cli login did not finish")
	h.press("enter")
	if len(h.execs) != 3 {
		t.Fatalf("the terminal was handed over %d times, want 3", len(h.execs))
	}
	h.contains("Checked 12 fields", "Logged in to Proton Pass.")
	h.press("f")
	h.contains("Set SECRET_KEY")
	h.press("ctrl+g")
	if n := len(h.calls("LoginWeb")); n != 3 {
		t.Errorf("%d logins, want no more after the first good one", n)
	}
	h.contains("SECRET_KEY is saved in Proton Pass. 2 still missing")
}

// The login window says how long the login lasts, and speaks of pass-cli's
// own login only when there is one.
func TestLoginWindow(t *testing.T) {
	for _, own := range []bool{false, true} {
		h := newHarness(t, fakebackend.Options{PassCLILogin: own}, 80, 24, Options{Tab: TabSecrets})
		h.press("c")
		h.contains("until you close nixlxc, or press l on the")
		if own {
			h.contains("pass-cli itself is also logged in on this computer", "pass-cli logout")
		} else {
			h.lacks("pass-cli itself")
		}
		h.b.LoginErr = errors.New("pass-cli login did not finish (exit status 1)")
		h.press("enter")
		h.contains("Not logged in: pass-cli login did not finish", "log in with the browser")
		h.checkGeometry()
	}
}

// The Secrets tab says whether it is logged in, whatever the check is doing.
func TestSecretsTabShowsLogin(t *testing.T) {
	h := newHarness(t, fakebackend.Options{}, 80, 24, Options{Tab: TabSecrets})
	h.contains("Proton Pass: not logged in")
	h.press("c", "enter")
	h.contains("Proton Pass: logged in as editor", "Checked 12 fields")
	h.m.audit.err = errors.New("offline")
	h.contains("Proton Pass: logged in as editor", "The check failed")
	h.press("l")
	h.contains("Proton Pass: not logged in")
}

// Write access comes before typing: with a read-only session, no value is
// asked for until there is a login that can store it.
func TestWriteLoginBeforeTyping(t *testing.T) {
	h := newHarness(t, fakebackend.Options{Session: state.Viewer}, 100, 30, Options{Tab: TabSecrets})
	h.press("f")
	h.contains("Log in to Proton Pass")
	h.lacks("Type it again")
	h.press("esc")
	h.lacks("Type it again")
	h.press("f", "enter")
	h.contains("Set SECRET_KEY", "Type it again")
}

func TestSecretSavedOneAtATime(t *testing.T) {
	h := newHarness(t, fakebackend.Options{Session: state.Editor}, 80, 24, Options{Tab: TabSecrets})
	h.contains("Checked 12 fields")
	h.press("f")
	h.contains("Set SECRET_KEY", "What it is:", "Where to get it:", "ctrl+g generate")
	const secret = "Sup3r-S3cret-Value"
	h.typeText(secret)
	h.press("enter")
	h.typeText(secret + "x")
	h.press("enter")
	h.contains("The two values are different")
	if n := h.calls("SaveSecret"); len(n) > 0 {
		t.Fatalf("saved %v", n)
	}
	// Saving fails: what was typed is kept, and enter tries again.
	h.b.SaveErr = errors.New("Proton Pass could not be reached")
	h.typeText(secret)
	h.press("enter")
	h.typeText(secret)
	h.press("enter")
	h.contains("SECRET_KEY was not saved: Proton Pass could not be reached.", "Press enter to", "(18 characters)")
	h.press("enter")
	if got := h.calls("SaveSecret"); len(got) != 2 || got[1] != "SaveSecret paperless SECRET_KEY" {
		t.Fatalf("saves: %v", got)
	}
	// Back at the table, on the same field, in its new state. The next
	// field is not opened by itself.
	if len(h.m.modals) != 0 || h.m.screen != screenDashboard {
		t.Fatal("something else opened after saving")
	}
	r := h.m.secRows()[h.m.secrets.cur]
	if f := h.m.items[r.item].Fields[r.field]; f.Name != "SECRET_KEY" || f.State != state.FieldOK {
		t.Fatalf("the cursor is on %+v", f)
	}
	h.contains("SECRET_KEY is saved in Proton Pass. 2 still missing: press f for the next one.")
	h.checkGeometry()
	// f goes on with the next one.
	h.press("f")
	h.contains("Set ADMIN_PASSWORD")
	h.press("esc")
	h.contains("ADMIN_PASSWORD was not changed.")
	h.checkHidden(secret)
}

// The session ended while a value was being typed: enter asks for a login
// and then saves it, without typing it again.
func TestSaveAfterSessionEnded(t *testing.T) {
	h := newHarness(t, fakebackend.Options{Session: state.Editor}, 100, 30, Options{Tab: TabSecrets})
	h.press("f")
	h.typeText("value-1")
	h.press("enter")
	h.typeText("value-1")
	h.b.Logout()
	h.press("enter")
	h.contains("Log in to Proton Pass", "to save this value")
	h.press("enter")
	h.contains("SECRET_KEY is saved in Proton Pass.")
	h.checkHidden("value-1")
}

// A slow save goes on in the background: the next field can be filled in
// meanwhile, quitting waits for it, and a value that could not be saved
// comes back instead of being lost.
func TestSavingInBackground(t *testing.T) {
	h := newHarness(t, fakebackend.Options{Session: state.Editor}, 100, 30, Options{Tab: TabSecrets})
	start := func(k string) tea.Cmd { // press k in the box, holding its save back
		_, cmd := h.m.topModal().key(h.m, keyMsg(k))
		return cmd
	}
	h.press("f")
	h.typeText("value-1")
	h.press("enter")
	h.typeText("value-1")
	first := start("enter")
	h.contains("Saving to Proton Pass")
	h.press("esc")
	h.contains("SECRET_KEY is being saved", " saving")
	h.press("q")
	h.contains("A secret is still being saved.")
	h.press("e")
	h.contains("SECRET_KEY is still being saved.")
	if h.quit || len(h.m.modals) != 0 {
		t.Fatal("quit or reopened while saving")
	}
	// f skips the one being saved.
	h.press("f")
	h.contains("Set ADMIN_PASSWORD")
	// The first save fails: its box waits below the one in use.
	h.b.SaveErr = errors.New("Proton Pass could not be reached")
	h.run(first)
	h.settle()
	h.contains("Set ADMIN_PASSWORD")
	h.press("ctrl+g")
	h.contains("Set SECRET_KEY", "SECRET_KEY was not saved", "(7 characters)")
	h.press("enter")
	h.contains("SECRET_KEY is saved in Proton Pass. 1 still missing")
	h.checkHidden("value-1")
	h.press("q")
	if !h.quit {
		t.Fatal("did not quit afterwards")
	}
}

func TestSettingsValidation(t *testing.T) {
	h := newHarness(t, fakebackend.Options{}, 100, 30, Options{Tab: TabSettings})
	h.contains("Proxmox entry node", "pve1.example.invalid", "✓ saved", "Custom NAS export paths", "! no host uses it")
	h.press("enter", "ctrl+u")
	h.typeText("bad host")
	h.press("enter")
	h.contains("! not saved yet", "s save", "Saved value: pve1.example.invalid")
	h.press("s")
	h.contains("Nothing was saved: 1 setting is not valid", "✗ not valid", "for example pve1.example.invalid")
	h.press("u")
	h.contains("✓ saved")
	h.lacks("not valid")
}

func TestSettingsHelpAndSecretFlag(t *testing.T) {
	// Every base field carries help text; a secret field is edited masked.
	for _, f := range baseFields {
		if f.help == "" {
			t.Errorf("setting %s has no help", f.key)
		}
	}
	h := newHarness(t, fakebackend.Options{}, 100, 30, Options{Tab: TabSettings})
	saved := baseFields
	t.Cleanup(func() { baseFields = saved })
	baseFields = append(append([]setField(nil), saved...), setField{
		key: "TEST_TOKEN", label: "Test token", help: "Line one of the help.\nLine two of the help.", secret: true,
		get: func(*state.Settings) string { return testToken },
		set: func(_ *state.Settings, v string) { testToken = v },
	})
	h.m.setTab.cur = len(baseFields) - 1
	h.press("enter")
	h.typeText("hidden-value-42")
	h.contains("Line one of the help.", "Line two of the help.", "15 characters")
	h.lacks("hidden-value-42")
	h.press("enter")
	h.contains("set (hidden)")
	h.lacks("hidden-value-42")
}

func TestFirstRun(t *testing.T) {
	h := newHarness(t, fakebackend.Options{FirstRun: true}, 80, 24, Options{Tab: TabHosts})
	if h.m.tab != TabSettings {
		t.Fatal("first run did not open on Settings")
	}
	h.contains("Welcome.", "in the repository", "Settings ! not set up yet")
	for _, c := range h.b.CallLog() {
		if c == "Cluster" || c == "NAS" {
			t.Errorf("read %s before there were settings", c)
		}
	}
	h.checkGeometry()
	h.press("1")
	h.contains("no settings yet")
}

func TestHelpOverlay(t *testing.T) {
	h := newHarness(t, fakebackend.Options{}, 80, 24, Options{})
	h.press("?")
	h.contains("Help", "deploy the selected hosts", "scroll this text")
	h.checkGeometry()
	h.press("pgdown")
	h.contains("good", "needs attention", "wrong or missing")
	h.press("esc")
	h.lacks("wrong or missing")
}

func TestQuit(t *testing.T) {
	h := newHarness(t, fakebackend.Options{}, 80, 24, Options{})
	h.press("q")
	if !h.quit {
		t.Fatal("q did not quit")
	}
	h = newHarness(t, fakebackend.Options{}, 80, 24, Options{})
	h.run(h.m.startRun(state.Plan{Title: "Slow", Run: func(ctx context.Context, p state.Progress) error {
		<-ctx.Done()
		return state.ErrCancelled
	}}))
	h.settle()
	h.press("esc", "q")
	if h.quit {
		t.Fatal("q quit while a plan was running, without asking")
	}
	h.contains("A plan is still running")
	h.press("y")
	if !h.quit {
		t.Fatal("confirming did not quit")
	}
}

func TestEveryScreenFits(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {100, 30}, {140, 40}, {200, 60}} {
		h := newHarness(t, fakebackend.Options{Session: state.Viewer}, size[0], size[1], Options{})
		for _, tab := range []string{"1", "2", "3", "4", "5"} {
			h.press(tab)
			h.checkGeometry()
			h.press("?")
			h.checkGeometry()
			h.press("esc")
		}
	}
}

func TestNoColor(t *testing.T) {
	h := newHarness(t, fakebackend.Options{Session: state.Viewer}, 100, 30, Options{NoColor: true})
	for _, tab := range []string{"1", "2", "3", "4", "5"} {
		h.press(tab)
		f := h.m.render()
		if strings.Contains(f, "\x1b[38") || strings.Contains(f, "\x1b[48") || strings.Contains(f, "\x1b[3") && strings.Contains(f, ";2;") {
			t.Fatalf("tab %s uses colour with NoColor set", tab)
		}
	}
	// The states are still told apart by their symbols and words.
	h.press("1")
	h.contains("✓ running", "! stopped", "✗ conflict")
}

func TestASCII(t *testing.T) {
	h := newHarness(t, fakebackend.Options{Session: state.Viewer}, 100, 30, Options{ASCII: true})
	s := h.screen()
	for _, r := range "✓✗·›…─│" {
		if strings.ContainsRune(s, r) {
			t.Errorf("ASCII mode draws %q", r)
		}
	}
	h.contains("+ running", "x conflict")
}

func TestNoColorEnvironment(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	if o := (Options{}).resolve(); !o.NoColor {
		t.Fatal("NO_COLOR was not honoured")
	}
}

func TestParseTab(t *testing.T) {
	for in, want := range map[string]Tab{"secrets": TabSecrets, "nas": TabNAS, "setup": TabSettings, "certs": TabCerts, "hosts": TabHosts} {
		if got, ok := ParseTab(in); !ok || got != want {
			t.Errorf("ParseTab(%q) = %v, %v", in, got, ok)
		}
	}
}

var testToken string

// --- the Proxmox API settings -------------------------------------------------

// settingRow selects the settings row for key.
func settingRow(t *testing.T, h *harness, key string) {
	t.Helper()
	h.m.tab = TabSettings
	for i, f := range h.m.setTab.fields(h.m) {
		if f.key == key {
			h.m.setTab.cur = i
			h.m.setTab.detail = 0
			return
		}
	}
	t.Fatalf("no setting %s", key)
}

// noFrameHas fails when any frame drawn so far, or any recorded backend
// call, contains s.
func (h *harness) noFrameHas(s string) {
	h.t.Helper()
	for i, f := range h.frames {
		if strings.Contains(f, s) {
			h.t.Fatalf("frame %d shows %q:\n%s", i, s, ansi.Strip(f))
		}
	}
	for _, c := range h.b.CallLog() {
		if strings.Contains(c, s) {
			h.t.Fatalf("a recorded call holds %q: %q", s, c)
		}
	}
}

func TestAPITokenEntryProbeAndPin(t *testing.T) {
	const secret = "6b1f0c2d-8e4a-4f3b-9c7d-2a5e8f1b3c4d"
	h := newHarness(t, fakebackend.Options{}, 100, 40, Options{Tab: TabSettings})
	h.contains("Proxmox API (optional)", "API address", "default: https://pve1.example.invalid:8006", "API token secret", "not set")
	// Without a token the cluster is read over SSH, and the Hosts tab says so.
	h.press("1")
	h.contains("read over SSH")
	h.lacks("Proxmox API")

	settingRow(t, h, state.FieldAPITokenID)
	h.press("enter")
	h.typeText("nixlxc@pve!dashboard")
	h.press("enter")
	settingRow(t, h, state.FieldAPITokenSecret)
	h.update(tea.WindowSizeMsg{Width: 100, Height: 40})
	// The help pane carries the backend's instructions in full.
	h.contains("It is never shown", "t test the connection", "h token instructions")
	h.press("pgdown", "pgdown")
	h.contains("VM.Audit privilege on /vms", "shift+↑↓ or [ ] scrolls")
	h.press("enter")
	h.update(tea.PasteMsg{Content: secret})
	h.settle()
	h.contains("36 characters")
	h.press("enter")
	h.contains("new secret typed (hidden)", "! not saved yet")
	h.noFrameHas(secret)

	// The full instructions, in their own scrollable window.
	h.press("h")
	h.contains("How to create the Proxmox API token", "pveum role add NixlxcRead")
	for i := 0; i < 20; i++ {
		h.press("down")
	}
	h.contains("In this demo the server's fingerprint is")
	h.press("esc")

	// Test: the certificate is not trusted yet, so the token is not sent.
	h.press("t")
	h.contains("Testing the Proxmox API", "Presented", fakebackend.FakeFingerprint[:47], "Valid until",
		"not trusted yet", "not sent, because the certificate is not trusted", "openssl x509", "p pin this fingerprint")
	if h.m.setTab.draft.APIFingerprint != "" {
		t.Fatal("the fingerprint was pinned without a keypress")
	}
	h.press("p")
	if h.m.setTab.draft.APIFingerprint != fakebackend.FakeFingerprint {
		t.Fatalf("p did not pin the fingerprint: %q", h.m.setTab.draft.APIFingerprint)
	}
	// Tested again with the pin and the unsaved token.
	h.contains("matches the pinned fingerprint", "Token", "accepted", "Everything works. Press s")
	h.lacks("p pin this fingerprint")
	h.press("esc", "s")
	h.contains("Settings saved")
	if st, _ := h.b.Settings(); !st.APITokenSet || st.APIFingerprint != fakebackend.FakeFingerprint || st.APITokenID != "nixlxc@pve!dashboard" {
		t.Fatalf("saved settings: %+v", st)
	}
	h.contains("set (hidden)")
	h.press("1")
	h.contains("read through the Proxmox API")
	h.noFrameHas(secret)
	h.checkGeometry()
}

func TestAPIBadSecretIsNotKept(t *testing.T) {
	h := newHarness(t, fakebackend.Options{}, 100, 30, Options{Tab: TabSettings})
	settingRow(t, h, state.FieldAPITokenID)
	h.press("enter")
	h.typeText("nixlxc@pve!dashboard")
	h.press("enter")
	settingRow(t, h, state.FieldAPITokenSecret)
	h.press("enter")
	h.typeText("not-a-uuid-secret-value")
	h.press("enter", "s")
	h.contains("Nothing was saved", "a UUID like")
	if h.m.setTab.draft.APITokenSecret != "" {
		t.Fatal("a refused secret stays in the form")
	}
	h.noFrameHas("not-a-uuid-secret-value")
}

func TestAPIFingerprintMismatch(t *testing.T) {
	h := newHarness(t, fakebackend.Options{API: "mismatch"}, 100, 40, Options{})
	// The Hosts tab says it loudly, with the whole reason, and does not
	// fall back to SSH.
	h.contains("WARNING: The cluster could not be read through the Proxmox API", "does NOT match the pinned fingerprint",
		"read through the Proxmox API")
	h.lacks("✓ running")
	settingRow(t, h, state.FieldAPIFingerprint)
	h.press("t")
	h.contains("WARNING: the server presented a different certificate", "Pinned", "Presented",
		fakebackend.OldFingerprint[:47], fakebackend.FakeFingerprint[:47], "does NOT match the pinned fingerprint")
	h.lacks("p pin this fingerprint", "openssl x509")
	h.press("p")
	if h.m.setTab.draft.APIFingerprint != fakebackend.OldFingerprint {
		t.Fatal("p re-pinned a changed certificate")
	}
	h.press("esc")
	h.contains("Check a changed certificate on the node")
	h.checkGeometry()
}

func TestAPIErrorsPointToSettings(t *testing.T) {
	for _, sc := range []string{"untrusted", "rejected"} {
		h := newHarness(t, fakebackend.Options{API: sc}, 100, 30, Options{})
		h.contains("could not be read through the Proxmox API", "Settings tab (4)", "press t to test it")
		h.lacks("WARNING")
	}
}

func TestAPIOKAndRemoveToken(t *testing.T) {
	h := newHarness(t, fakebackend.Options{API: "ok"}, 100, 40, Options{})
	h.contains("read through the Proxmox API", "✓ running")
	settingRow(t, h, state.FieldAPITokenSecret)
	h.contains("set (hidden)", "x remove the token")
	h.press("x")
	h.contains("Remove the API token?")
	h.press("y")
	h.contains("removed when you save")
	h.press("s")
	h.contains("Settings saved")
	if st, _ := h.b.Settings(); st.APITokenSet || st.APITokenID != "" {
		t.Fatalf("the token is still saved: %+v", st)
	}
	h.press("1")
	h.contains("read over SSH")
}

// apiless hides the fake's API side.
type apiless struct{ state.Backend }

func TestNoAPIBackendHidesControls(t *testing.T) {
	b := fakebackend.New(fakebackend.Options{})
	h := newHarnessWith(t, b, apiless{b}, 100, 40, Options{Tab: TabSettings})
	h.lacks("Proxmox API", "API token")
	for _, f := range h.m.setTab.fields(h.m) {
		if f.api {
			t.Fatalf("API field %s shown without an API backend", f.key)
		}
	}
	h.press("t", "h", "x")
	if len(h.m.modals) != 0 {
		t.Fatal("an API key did something without an API backend")
	}
}

func TestStaleOverrideRemoved(t *testing.T) {
	h := newHarness(t, fakebackend.Options{}, 100, 40, Options{Tab: TabSettings})
	h.contains("NAS_PATH_OLDPHOTOS", "! no host uses it", "Settings ! 1 unused path")
	settingRow(t, h, "NAS_PATH_OLDPHOTOS")
	h.press("d")
	h.contains("removed when you save")
	h.press("s")
	h.contains("Settings saved")
	h.lacks("NAS_PATH_OLDPHOTOS", "unused path")
}

func TestWrapHelpKeepsCommandsWhole(t *testing.T) {
	in := "Run this:\n  pveum user token modify nixlxc@pve dashboard --expire $(date -d '+1 year' +%s) --regenerate 1\nThen save it."
	got := wrapHelp(in, 60)
	for _, l := range got {
		if width(l) > 60 {
			t.Errorf("line wider than 60: %q", l)
		}
	}
	joined := strings.Join(got, "\n")
	if !strings.Contains(joined, " \\\n") || strings.Contains(joined, "--\nregenerate") {
		t.Errorf("the command was not broken with a continuation:\n%s", joined)
	}
	// Pasted into a shell, the pieces are the same command again.
	cmd := strings.ReplaceAll(strings.Join(got[1:len(got)-1], "\n"), " \\\n", " ")
	if strings.Join(strings.Fields(cmd), " ") != "pveum user token modify nixlxc@pve dashboard --expire $(date -d '+1 year' +%s) --regenerate 1" {
		t.Errorf("the command changed: %q", cmd)
	}
}

// A host left out of the tailnet is not a problem to fix, and t turns it on
// and off.
func TestTailnetSwitch(t *testing.T) {
	h := newHarness(t, fakebackend.Options{}, 110, 34, Options{})
	hostIndex(t, h, "vaultwarden")
	h.contains("✗ not joined", "Press j to join it", "t leave out of the tailnet")
	before := h.m.hostLevel(h.m.inv.Hosts[h.m.hosts.cur])
	h.press("t")
	h.contains("· off", "Off. Press t to include it.", "vaultwarden is left out", "t include in the tailnet")
	h.lacks("not joined", "Press j to join it", "j join the tailnet")
	if c := h.m.tailnetCell(h.m.inv.Hosts[h.m.hosts.cur]); before != lvBad || c.l != lvUnknown {
		t.Errorf("before %v, tailnet cell after %+v", before, c)
	}
	h.press("j")
	h.contains("Press t to include it first.")
	if len(h.calls("PlanJoin")) != 0 {
		t.Error("planned a join for a host that is left out")
	}
	h.press("t", "j")
	h.contains("Join vaultwarden to the tailnet")
	h.checkGeometry()
}

func TestUpdateHost(t *testing.T) {
	h := newHarness(t, fakebackend.Options{}, 110, 34, Options{})
	hostIndex(t, h, "gitea")
	h.press("u")
	h.contains("Only a deployed container can be updated.")
	hostIndex(t, h, "music")
	h.press("pgdown")
	h.contains("Press u to add it")
	h.press("u")
	h.contains("Review the plan: Update music", "y accept and run")
}

func TestPortsAndHostSettings(t *testing.T) {
	h := newHarness(t, fakebackend.Options{}, 110, 44, Options{})
	hostIndex(t, h, "immich")
	h.contains("Port 80", "leads nowhere. Press e", "Open ports", "2283/tcp", "Immich server (immich)", "5432/tcp", "inside only", "22/tcp", "tailnet and LAN")
	h.press("e")
	h.contains("Settings of immich", "Name on the tailnet", "Listening now", "2283   Immich server (immich)", "Push the change too")
	// A name that can't be one is refused, and nothing is lost.
	h.typeText("_x")
	h.press("enter")
	h.contains("Use lower-case letters", "immich_x")
	h.press("ctrl+u")
	h.typeText("photos")
	h.press("tab")
	h.typeText("2283")
	h.press("enter")
	h.contains("Update immich now?", "Saved and committed.", "the tailnet name photos, port 80 leading to 2283")
	if c := h.calls("SaveHost immich"); len(c) != 2 || !strings.Contains(c[1], "push=false") {
		t.Errorf("saves: %v", c)
	}
	h.press("n")
	h.contains("update waiting", "Not on the container yet: the tailnet name photos, port 80 leading to 2283.", "u update now",
		"leads to port 2283, Immich server (immich).")
	h.checkGeometry()
	h.press("u", "y")
	h.contains("Finished: Update immich")
	h.press("enter")
	h.lacks("update now")
	// A container from before the settings were recorded has an update waiting.
	hostIndex(t, h, "vaultwarden")
	h.contains("set up before nixlxc recorded its settings", "update waiting")
}

// A host on the certificate network only has no tailnet to join or leave.
func TestOfflineHost(t *testing.T) {
	h := newHarness(t, fakebackend.Options{}, 130, 40, Options{})
	hostIndex(t, h, "immich")
	h.m.inv.Hosts[h.m.hosts.cur].Offline = true
	h.m.inv.Hosts[h.m.hosts.cur].Tailnet = false
	h.contains("Off: it is only on the certificate network")
	h.lacks("include in the tailnet", "name and port 80")
	for _, k := range []string{"t", "e", "j"} {
		h.press(k)
		h.contains("immich is only on the certificate network, so it can't join the tailnet.")
	}
	if c := h.calls("SaveHost"); len(c) != 0 || len(h.m.modals) != 0 {
		t.Errorf("saved: %v", c)
	}
}

// Saving drops the fields no template uses, so the box says which.
func TestEntryNamesFieldsItDeletes(t *testing.T) {
	h := newHarness(t, fakebackend.Options{Session: state.Editor}, 110, 40, Options{Tab: TabSecrets})
	for i, r := range h.m.secRows() {
		if r.field >= 0 && h.m.items[r.item].Fields[r.field].Name == "ADMIN_TOKEN" {
			h.m.secrets.cur = i
		}
	}
	h.press("e")
	h.contains("Set ADMIN_TOKEN", "Saving deletes OLD_ADMIN_TOKEN from this item")
}
