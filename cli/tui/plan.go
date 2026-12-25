package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/KleinDev0/NixOS/cli/state"
)

// --- building a plan ----------------------------------------------------------

type planMsg struct {
	gen  int
	plan state.Plan
	err  error
	// what and build: how it was asked for, to work it out again after a
	// login.
	what  string
	build planBuilder
}

// planBuilder is what an action hands to startPlan: it reads and returns
// the plan. It runs in a command, off the UI goroutine.
type planBuilder func(ctx context.Context) (state.Plan, error)

// startPlan shows a "working it out" box and builds the plan in the
// background. Nothing changes until the user accepts what comes back.
func (m *model) startPlan(what string, build planBuilder) tea.Cmd {
	if m.refuseWhileRunning() {
		return nil
	}
	m.planGen++
	gen := m.planGen
	m.pushModal(&busyModal{gen: gen, text: what})
	ctx := m.ctx
	return func() tea.Msg {
		p, err := build(ctx)
		return planMsg{gen: gen, plan: p, err: err, what: what, build: build}
	}
}

func (m *model) onPlan(msg planMsg) tea.Cmd {
	found := false
	m.closeModalWhere(func(md modal) bool {
		b, ok := md.(*busyModal)
		if ok && b.gen == msg.gen {
			found = true
			return true
		}
		return false
	})
	if !found || msg.gen != m.planGen {
		return nil // the user backed out while it was being built
	}
	if msg.err != nil {
		if errors.Is(msg.err, state.ErrCancelled) {
			return nil
		}
		var ln *state.LoginNeeded
		if errors.As(msg.err, &ln) {
			node := ln.Node
			m.pushModal(&confirmModal{
				title: "A login is needed first",
				text:  ln.Reason + "\n\nLog in now? ssh asks for the password on this terminal, and then the plan is worked out again.",
				yes:   "log in to " + nodeLabel(node),
				no:    "not now",
				onYes: func(m *model) tea.Cmd {
					what, build := msg.what, msg.build
					m.afterConnect = func(m *model) tea.Cmd { return m.startPlan(what, build) }
					return m.connect(node)
				},
			})
			return nil
		}
		m.pushModal(&messageModal{title: "The plan could not be worked out", l: lvBad, text: errSentence(msg.err)})
		return nil
	}
	m.review = &reviewState{plan: msg.plan}
	m.review.resize(m)
	m.screen = screenReview
	return nil
}

// --- reviewing a plan -----------------------------------------------------------

type reviewState struct {
	plan state.Plan
	vp   viewport.Model
	w    int
}

func (r *reviewState) resize(m *model) {
	w, h := m.w, m.h
	r.w = w
	r.vp = viewport.New(viewport.WithWidth(w), viewport.WithHeight(max(1, h-4)))
	r.vp.SetContentLines(m.planLines(r.plan, w))
}

func (r *reviewState) canRun() bool {
	return len(r.plan.Blockers) == 0 && r.plan.Run != nil
}

func (m *model) planLines(p state.Plan, w int) []string {
	th := m.th
	var out []string
	if p.Summary != "" {
		out = append(out, wrapLines(p.Summary, w-2)...)
		out = append(out, "")
	}
	destructive := 0
	for _, s := range p.Steps {
		if s.Destructive {
			destructive++
		}
	}
	if len(p.Blockers) > 0 {
		out = append(out, th.bad.Bold(true).Render(fmt.Sprintf("This plan cannot run. %d %s must be fixed first:",
			len(p.Blockers), plural(len(p.Blockers), "thing", "things"))))
		for _, b := range p.Blockers {
			out = append(out, wrapIndent("  "+th.glyph(lvBad, 0)+" ", b, w)...)
		}
		out = append(out, "")
	}
	if len(p.Warnings) > 0 {
		out = append(out, th.warn.Bold(true).Render("Worth knowing before you accept:"))
		for _, wn := range p.Warnings {
			out = append(out, wrapIndent("  "+th.glyph(lvWarn, 0)+" ", wn, w)...)
		}
		out = append(out, "")
	}
	if destructive > 0 {
		out = append(out, wrapIndent(th.glyph(lvBad, 0)+" ", th.danger.Render(fmt.Sprintf(
			"%d %s something that cannot be brought back. %s marked DESTRUCTIVE below.",
			destructive, plural(destructive, "step deletes or replaces", "steps delete or replace"), plural(destructive, "It is", "They are"))), w)...)
		out = append(out, "")
	}
	if p.Run == nil && len(p.Blockers) == 0 {
		out = append(out, th.mark(lvGood, "There is nothing to do: everything is already the way this plan would leave it.", 0))
		return out
	}
	if len(p.Steps) == 0 {
		return out
	}
	out = append(out, th.bold.Render(fmt.Sprintf("What will happen, in order (%d %s):", len(p.Steps), plural(len(p.Steps), "step", "steps"))))
	// Group consecutive steps by target, keeping the plan's order.
	n := 0
	last := "\x00"
	for _, s := range p.Steps {
		if s.Target != last {
			out = append(out, "")
			t := s.Target
			if t == "" {
				t = "General"
			}
			out = append(out, "  "+th.accent.Bold(true).Render(t))
			last = s.Target
		}
		n++
		num := fmt.Sprintf("    %2d. ", n)
		text := s.Action
		if s.Destructive {
			text = th.danger.Render("DESTRUCTIVE") + " " + text
		}
		out = append(out, wrapIndent(num, text, w)...)
		if s.Detail != "" {
			for _, l := range wrapLines(s.Detail, w-len(num)-2) {
				out = append(out, strings.Repeat(" ", len(num))+th.dim.Render(l))
			}
		}
	}
	return out
}

func (m *model) reviewView(w, h int) []string {
	r := m.review
	if r.w != w {
		r.resize(m)
	}
	var hs []hint
	if r.canRun() {
		hs = append(hs, hint{"y", "accept this plan and run it"})
	}
	hs = append(hs, hint{"esc", "go back without changing anything"}, hint{m.th.arrows() + " pgup pgdn", "scroll"}, hint{"?", "help"})
	foot := m.footerLines(w, hs, 2)
	title := "Review the plan: " + r.plan.Title
	out := []string{m.th.trunc(m.th.title.Render(title), w), m.th.hline(w)}
	bodyH := h - 3 - len(foot)
	r.vp.SetHeight(bodyH)
	body := strings.Split(r.vp.View(), "\n")
	out = append(out, m.th.block(body, w, bodyH)...)
	var status string
	switch {
	case len(r.plan.Blockers) > 0:
		status = m.th.mark(lvBad, "Nothing can run until the problems above are fixed. Nothing has been changed.", 0)
	case r.plan.Run == nil:
		status = m.th.mark(lvGood, "Nothing needs to change.", 0)
	case !r.vp.AtBottom():
		status = m.th.mark(lvUnknown, "Nothing has changed yet. There is more below; scroll down to read all of it.", 0)
	case roleRank(r.plan.NeedsRole) > roleRank(m.b.Session()):
		status = m.th.mark(lvWarn, "Nothing has changed yet. Running this needs a Proton Pass login; you will be asked for it.", 0)
	default:
		status = m.th.mark(lvUnknown, "Nothing has changed yet. Read the steps, then accept or go back.", 0)
	}
	out = append(out, m.th.trunc(status, w))
	return append(out, foot...)
}

func (m *model) reviewKey(k tea.KeyPressMsg) tea.Cmd {
	r := m.review
	switch k.String() {
	case "esc", "backspace", "q":
		m.review = nil
		m.screen = screenDashboard
		m.setFlash(lvUnknown, "Plan not run. Nothing was changed.")
		return nil
	case "y", "Y":
		if !r.canRun() {
			return nil
		}
		plan := r.plan
		return m.withRole(plan.NeedsRole, "to run this plan", func(m *model) tea.Cmd {
			return m.startRun(plan)
		})
	case "?":
		m.pushModal(&helpModal{})
		return nil
	case "ctrl+c":
		return tea.Quit
	}
	var cmd tea.Cmd
	r.vp, cmd = r.vp.Update(k)
	return cmd
}

func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}

// --- running a plan --------------------------------------------------------------

type runStepMsg struct {
	id    int
	title string
}

type runLineMsg struct {
	id   int
	warn bool
	text string
}

type runOutMsg struct {
	id   int
	data []byte
}

type runDoneMsg struct {
	id  int
	err error
}

type runStep struct {
	title string
	lines []runLine
}

type runLine struct {
	warn bool
	text string
}

type runState struct {
	id      int
	plan    state.Plan
	cancel  context.CancelFunc
	started time.Time
	ended   time.Time
	done    bool
	err     error
	steps   []runStep
	out     []string
	partial string
	vp      viewport.Model
	follow  bool
	exited  chan struct{}
	seen    bool // the user has looked at the result
	stopAsk bool // the user asked to stop it
}

func (r *runState) finished() bool { return r.done }

const maxOutputLines = 5000

// progress implements state.Progress by sending messages into the program.
type progress struct {
	id   int
	send func(tea.Msg)
}

func (p *progress) Step(title string) { p.send(runStepMsg{id: p.id, title: title}) }
func (p *progress) Info(line string)  { p.send(runLineMsg{id: p.id, text: line}) }
func (p *progress) Warn(line string)  { p.send(runLineMsg{id: p.id, warn: true, text: line}) }
func (p *progress) Output() io.Writer { return outWriter{p} }

type outWriter struct{ p *progress }

func (w outWriter) Write(b []byte) (int, error) {
	c := make([]byte, len(b))
	copy(c, b)
	w.p.send(runOutMsg{id: w.p.id, data: c})
	return len(b), nil
}

func (m *model) startRun(plan state.Plan) tea.Cmd {
	if m.running() {
		return nil
	}
	m.runSeq++
	ctx, cancel := context.WithCancel(m.ctx)
	r := &runState{
		id:      m.runSeq,
		plan:    plan,
		cancel:  cancel,
		started: time.Now(),
		follow:  true,
		exited:  make(chan struct{}),
	}
	m.run = r
	m.flash = ""
	m.review = nil
	m.screen = screenRun
	r.resize(m)
	pr := &progress{id: r.id, send: m.send}
	run := plan.Run
	return tea.Batch(m.startTick(), func() tea.Msg {
		defer close(r.exited)
		err := run(ctx, pr)
		return runDoneMsg{id: r.id, err: err}
	})
}

func (r *runState) resize(m *model) {
	h := r.outputHeight(m.w, m.h)
	if r.vp.Width() == 0 {
		r.vp = viewport.New(viewport.WithWidth(m.w), viewport.WithHeight(h))
	} else {
		r.vp.SetWidth(m.w)
		r.vp.SetHeight(h)
	}
	r.vp.SetContentLines(r.out)
	if r.follow {
		r.vp.GotoBottom()
	}
}

func (r *runState) outputHeight(w, h int) int {
	// title, rule, steps block, output rule, output, status, footer
	stepsH := r.stepsHeight(h)
	return max(3, h-4-stepsH-1)
}

func (r *runState) stepsHeight(h int) int {
	n := 0
	for _, s := range r.steps {
		n += 1 + min(len(s.lines), 3)
	}
	if n == 0 {
		n = 1
	}
	if r.done {
		n += 3
	}
	return min(n, max(3, h/2-2))
}

func (m *model) onRun(msg tea.Msg) tea.Cmd {
	r := m.run
	if r == nil {
		return nil
	}
	switch msg := msg.(type) {
	case runStepMsg:
		if msg.id != r.id {
			return nil
		}
		r.steps = append(r.steps, runStep{title: msg.title})
	case runLineMsg:
		if msg.id != r.id {
			return nil
		}
		if len(r.steps) == 0 {
			r.steps = append(r.steps, runStep{title: "Starting"})
		}
		s := &r.steps[len(r.steps)-1]
		s.lines = append(s.lines, runLine{warn: msg.warn, text: msg.text})
	case runOutMsg:
		if msg.id != r.id {
			return nil
		}
		r.appendOutput(msg.data)
		r.vp.SetContentLines(r.out)
		if r.follow {
			r.vp.GotoBottom()
		}
	case runDoneMsg:
		if msg.id != r.id {
			return nil
		}
		r.done = true
		r.ended = time.Now()
		r.err = msg.err
		if r.partial != "" {
			r.out = append(r.out, r.partial)
			r.partial = ""
			r.vp.SetContentLines(r.out)
		}
		m.closeModalWhere(func(md modal) bool {
			c, ok := md.(*confirmModal)
			return ok && c.stopsRun
		})
		r.seen = m.screen == screenRun
		if m.screen != screenRun {
			if r.err == nil {
				m.setFlash(lvGood, r.plan.Title+": finished.")
			}
		}
		// Refresh everything behind the result.
		return m.refreshAll(true)
	}
	r.resize(m)
	return nil
}

func (r *runState) appendOutput(b []byte) {
	s := r.partial + string(b)
	s = ansi.Strip(s)
	s = strings.ReplaceAll(s, "\t", "    ")
	parts := strings.Split(s, "\n")
	r.partial = parts[len(parts)-1]
	for _, l := range parts[:len(parts)-1] {
		// A carriage return redraws the line; keep what was drawn last.
		if i := strings.LastIndex(strings.TrimRight(l, "\r"), "\r"); i >= 0 {
			l = l[i+1:]
		}
		r.out = append(r.out, strings.TrimRight(l, "\r"))
	}
	if over := len(r.out) - maxOutputLines; over > 0 {
		r.out = append([]string(nil), r.out[over:]...)
	}
}

func fmtDuration(d time.Duration) string {
	d = d.Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
}

func (m *model) runView(w, h int) []string {
	r := m.run
	th := m.th
	elapsed := time.Since(r.started)
	if r.done {
		elapsed = r.ended.Sub(r.started)
	}
	var head string
	switch {
	case !r.done:
		head = th.glyph(lvBusy, m.frame) + " " + th.title.Render("Running: "+r.plan.Title)
	case r.err == nil:
		head = th.glyph(lvGood, 0) + " " + th.title.Render("Finished: "+r.plan.Title)
	case errors.Is(r.err, state.ErrCancelled):
		head = th.glyph(lvWarn, 0) + " " + th.title.Render("Stopped: "+r.plan.Title)
	default:
		head = th.glyph(lvBad, 0) + " " + th.title.Render("Failed: "+r.plan.Title)
	}
	clock := th.dim.Render(fmtDuration(elapsed))
	head = th.trunc(head, w-width(clock)-2)
	head = head + strings.Repeat(" ", max(1, w-width(head)-width(clock))) + clock
	out := []string{head, th.hline(w)}

	// The checklist of stages.
	var steps []string
	for i, s := range r.steps {
		current := i == len(r.steps)-1
		l := lvGood
		if current {
			switch {
			case !r.done:
				l = lvBusy
			case r.err != nil && errors.Is(r.err, state.ErrCancelled):
				l = lvWarn
			case r.err != nil:
				l = lvBad
			}
		}
		title := s.title
		if current && !r.done {
			title = th.bold.Render(title)
		}
		steps = append(steps, th.glyph(l, m.frame)+" "+title)
		lines := s.lines
		if len(lines) > 3 && !current {
			lines = lines[len(lines)-3:]
		}
		for _, ln := range lines {
			if ln.warn {
				steps = append(steps, "    "+th.mark(lvWarn, asSentence(ln.text), 0))
			} else {
				steps = append(steps, "    "+th.dim.Render(asSentence(ln.text)))
			}
		}
	}
	if len(r.steps) == 0 {
		steps = append(steps, th.mark(lvBusy, "Starting.", m.frame))
	}
	var result []string
	if r.done {
		result = append(result, "")
		switch {
		case r.err == nil:
			result = append(result, wrapIndent(th.glyph(lvGood, 0)+" ", th.good.Render("Done. Everything in the plan finished in "+fmtDuration(elapsed)+". The dashboard has been refreshed."), w)...)
		case errors.Is(r.err, state.ErrCancelled):
			result = append(result, wrapIndent(th.glyph(lvWarn, 0)+" ", th.warn.Render("Stopped before the end. The stages before it finished and stay done; nothing after it ran."), w)...)
		default:
			failed := "the first stage"
			if len(r.steps) > 0 {
				failed = "“" + r.steps[len(r.steps)-1].title + "”"
			}
			result = append(result, wrapIndent(th.glyph(lvBad, 0)+" ", th.bad.Render("Failed during "+failed+". Stages before it finished. The error was:"), w)...)
			for _, l := range wrapLines(errSentence(r.err), w-4) {
				result = append(result, "    "+l)
			}
		}
	}
	// The checklist and the result take what they need, up to about half
	// the screen; the output gets the rest. The end of the checklist (the
	// current stage) and the whole result stay visible.
	stepsH := min(len(steps)+len(result), max(4, h*45/100))
	maxSteps := max(1, stepsH-len(result))
	if len(steps) > maxSteps {
		steps = append([]string{th.dim.Render(fmt.Sprintf("(%d earlier lines are hidden)", len(steps)-maxSteps+1))}, steps[len(steps)-maxSteps+1:]...)
	}
	all := append(steps, result...)
	stepsH = max(stepsH, min(len(all), h-8))
	out = append(out, th.block(all, w, stepsH)...)

	var hs []hint
	if r.done {
		hs = append(hs, hint{"enter", "back to the dashboard"})
	} else {
		hs = append(hs, hint{"esc", "hide this; the plan keeps running"}, hint{"ctrl+c", "stop the plan"})
	}
	hs = append(hs, hint{th.arrows() + " pgup pgdn", "scroll the output"}, hint{"end", "follow the end"}, hint{"?", "help"})
	foot := m.footerLines(w, hs, 2)

	// The raw output.
	outH := max(1, h-4-stepsH-len(foot))
	label := " Output "
	if len(r.out) == 0 && r.partial == "" {
		label = " Output (none yet) "
		if r.done {
			label = " Output (none) "
		}
	} else if !r.follow {
		label = " Output (scrolled back; press end to follow it again) "
	} else {
		label = " Output (following the end) "
	}
	out = append(out, th.hline(2)+th.dim.Render(label)+th.hline(w-2-width(label)))
	r.vp.SetWidth(w)
	r.vp.SetHeight(outH)
	if r.follow {
		r.vp.GotoBottom()
	}
	out = append(out, th.block(strings.Split(r.vp.View(), "\n"), w, outH)...)
	out = append(out, th.hline(w))
	return append(out, foot...)
}

func (m *model) runKey(k tea.KeyPressMsg) tea.Cmd {
	r := m.run
	switch k.String() {
	case "ctrl+c":
		if r.done {
			return tea.Quit
		}
		m.pushModal(&confirmModal{
			title:    "Stop the running plan?",
			text:     "The stage in progress is interrupted. Stages that already finished are not undone, so something may be left half-made, for example a container that was created but not set up yet. The result says where it stopped.",
			yes:      "stop the plan",
			no:       "keep it running",
			stopsRun: true,
			onYes: func(m *model) tea.Cmd {
				if m.run != nil && !m.run.done {
					m.run.stopAsk = true
					m.run.cancel()
				}
				return nil
			},
		})
		return nil
	case "q":
		if !r.done {
			m.pushModal(confirmQuit())
			return nil
		}
		m.screen = screenDashboard
		r.seen = true
		return nil
	case "esc", "enter", "backspace":
		m.screen = screenDashboard
		if r.done {
			r.seen = true
		}
		return nil
	case "?":
		m.pushModal(&helpModal{})
		return nil
	case "end", "G":
		r.follow = true
		r.vp.GotoBottom()
		return nil
	case "home", "g":
		r.follow = false
		r.vp.GotoTop()
		return nil
	}
	var cmd tea.Cmd
	r.vp, cmd = r.vp.Update(k)
	r.follow = r.vp.AtBottom()
	return cmd
}

func confirmQuit() *confirmModal {
	return &confirmModal{
		title:    "A plan is still running",
		text:     "Quitting now stops it part-way. Stages that already finished are not undone.",
		yes:      "stop the plan and quit",
		no:       "keep it running",
		stopsRun: true,
		onYes: func(m *model) tea.Cmd {
			if m.run != nil && !m.run.done {
				m.run.cancel()
			}
			return tea.Quit
		},
	}
}

// asSentence: a progress line ending in a full stop, as the run screen
// shows it. The backend's words are kept as they are: lines often start
// with a host or app name, which is lower case.
func asSentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}
	if r := s[len(s)-1]; r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
		s += "."
	}
	return s
}
