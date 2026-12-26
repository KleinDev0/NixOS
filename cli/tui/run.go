// Package tui is nixlxc's full-screen terminal UI: a dashboard of hosts,
// Proton Pass secrets, NAS mounts and local settings, where every change is
// shown as a plan and only happens once the user accepts it. Only a secret
// value typed on the Secrets tab is saved directly.
//
// It talks to the rest of nixlxc only through state.Backend.
package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/KleinDev0/NixOS/cli/state"
)

// Tab is one of the dashboard's top-level tabs.
type Tab int

const (
	TabHosts Tab = iota
	TabSecrets
	TabNAS
	TabSettings
	TabCerts
)

// ParseTab maps a subcommand or tab name ("hosts", "secrets", "nas",
// "settings" or "setup") to a Tab.
func ParseTab(name string) (Tab, bool) {
	switch strings.ToLower(name) {
	case "hosts", "status", "deploy":
		return TabHosts, true
	case "secrets":
		return TabSecrets, true
	case "nas":
		return TabNAS, true
	case "certificates", "certs":
		return TabCerts, true
	case "settings", "setup":
		return TabSettings, true
	}
	return TabHosts, false
}

// Options for Run.
type Options struct {
	// Tab is the tab the UI opens on. When there are no settings yet the UI
	// opens on Settings regardless.
	Tab Tab
	// ASCII uses plain ASCII glyphs instead of ✓ ✗ · and the braille
	// spinner. NIXLXC_ASCII=1 or TERM=linux turn it on too.
	ASCII bool
	// NoColor turns colour off. The NO_COLOR environment variable is
	// honoured as well.
	NoColor bool
	// Input and Output default to the process's terminal. Tests and the demo
	// harness may set them.
	Input  io.Reader
	Output io.Writer
	// Context, when cancelled, stops the UI: the terminal is restored and
	// Run returns nil. A running plan is cancelled too. The caller uses it
	// to give the terminal back before exiting on a signal.
	Context context.Context
}

func (o Options) resolve() Options {
	if os.Getenv("NO_COLOR") != "" {
		o.NoColor = true
	}
	if v := os.Getenv("NIXLXC_ASCII"); v != "" && v != "0" {
		o.ASCII = true
	}
	if os.Getenv("TERM") == "linux" {
		o.ASCII = true
	}
	return o
}

// Run starts the UI against b and returns when the user quits, or when
// opts.Context is cancelled. A panic inside the UI is caught: the terminal
// is restored and the error returned wraps tea.ErrProgramPanic.
func Run(b state.Backend, opts Options) error {
	opts = opts.resolve()
	parent := opts.Context
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	br := &bridge{done: ctx.Done()}
	m := newModel(ctx, b, opts)
	m.frontend = br

	popts := []tea.ProgramOption{tea.WithContext(ctx)}
	if opts.Input != nil {
		popts = append(popts, tea.WithInput(opts.Input))
	}
	if opts.Output != nil {
		popts = append(popts, tea.WithOutput(opts.Output))
	}
	p := tea.NewProgram(m, popts...)
	br.send = p.Send
	m.send = p.Send
	b.Attach(br)

	_, err := p.Run()
	cancel()
	// A plan that was still running has been cancelled; give it a moment to
	// clean up before the process exits.
	if r := m.run; r != nil {
		select {
		case <-r.exited:
		case <-time.After(10 * time.Second):
		}
	}
	switch {
	case errors.Is(err, tea.ErrProgramPanic):
		return err
	case errors.Is(err, tea.ErrProgramKilled), errors.Is(err, tea.ErrInterrupted):
		return nil
	}
	return err
}

// --- the Frontend the backend calls into ---------------------------------

// bridge implements state.Frontend. Its methods are called from backend
// goroutines; they hand a request to the program and wait for the reply.
type bridge struct {
	send func(tea.Msg)
	done <-chan struct{}
}

var _ state.Frontend = (*bridge)(nil)

type execReqMsg struct {
	cmd   *exec.Cmd
	why   string
	reply chan error
}

type execDoneMsg struct {
	reply chan error
	err   error
}

type askReqMsg struct {
	id    int64
	q     state.Prompt
	reply chan askAnswer
}

type askCancelMsg struct{ id int64 }

type askAnswer struct {
	value string
	err   error
}

var askSeq atomic.Int64

func (b *bridge) RunInTerminal(cmd *exec.Cmd, why string) error {
	if b.send == nil {
		return errors.New("the terminal UI is not running")
	}
	reply := make(chan error, 1)
	b.send(execReqMsg{cmd: cmd, why: why, reply: reply})
	select {
	case err := <-reply:
		return err
	case <-b.done:
		return state.ErrCancelled
	}
}

func (b *bridge) Ask(ctx context.Context, q state.Prompt) (string, error) {
	if b.send == nil {
		return "", errors.New("the terminal UI is not running")
	}
	id := askSeq.Add(1)
	reply := make(chan askAnswer, 1)
	b.send(askReqMsg{id: id, q: q, reply: reply})
	select {
	case a := <-reply:
		return a.value, a.err
	case <-ctx.Done():
		b.send(askCancelMsg{id: id})
		return "", state.ErrCancelled
	case <-b.done:
		return "", state.ErrCancelled
	}
}

// progName: the program's name as the user knows it.
func progName(c *exec.Cmd) string {
	if n := filepath.Base(c.Path); n == "pass-cli" {
		return n
	}
	return "ssh"
}

// termCommand runs an ssh (or similar) command on the real terminal after
// printing why it is about to ask something.
type termCommand struct {
	cmd *exec.Cmd
	why string
	out io.Writer
	// width of the terminal, for wrapping why
	width int
}

func (c *termCommand) SetStdin(r io.Reader) {
	if c.cmd.Stdin == nil {
		c.cmd.Stdin = r
	}
}

func (c *termCommand) SetStdout(w io.Writer) {
	c.out = w
	if c.cmd.Stdout == nil {
		c.cmd.Stdout = w
	}
}

func (c *termCommand) SetStderr(w io.Writer) {
	if c.cmd.Stderr == nil {
		c.cmd.Stderr = w
	}
}

func (c *termCommand) Run() error {
	if c.out != nil {
		w := c.width
		if w < 20 {
			w = 80
		}
		text := wrapLines("nixlxc: "+c.why, w-1)
		text = append(text, wrapLines("What you type next goes to "+progName(c.cmd)+", not to nixlxc.", w-1)...)
		fmt.Fprintf(c.out, "\r\n%s\r\n\r\n", strings.Join(text, "\r\n"))
	}
	return c.cmd.Run()
}
