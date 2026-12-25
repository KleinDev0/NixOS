package main

// Where human-facing output and questions go.
//
// In line mode (the subcommands) everything goes to stderr and questions are
// read from the terminal, as always. When a full-screen UI owns the terminal,
// nothing may write to it: a running plan reports through its
// state.Progress and asks through state.Frontend.Ask, and outside a plan
// stray log lines are dropped. Child processes then run in their own session
// (no controlling terminal), so neither ssh nor git can open /dev/tty to ask
// something or print on the screen.
//
// One operation runs at a time (opMu); reads may run alongside it, so read
// paths pass their own context and capture child output themselves.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/KleinDev0/NixOS/cli/state"
)

type operation struct {
	ctx context.Context
	p   state.Progress
	ask func(context.Context, state.Prompt) (string, error)
}

var outState struct {
	mu         sync.Mutex
	op         *operation // the running operation, nil when none
	uiOwnsTerm bool       // a full-screen UI has the terminal
}

// opMu: at most one operation (Plan.Run) at a time.
var opMu sync.Mutex

// setUIOwnsTerminal: from now on nothing writes to the terminal directly.
func setUIOwnsTerminal(v bool) {
	outState.mu.Lock()
	outState.uiOwnsTerm = v
	outState.mu.Unlock()
}

func uiOwnsTerminal() bool {
	outState.mu.Lock()
	defer outState.mu.Unlock()
	return outState.uiOwnsTerm
}

func currentOp() *operation {
	outState.mu.Lock()
	defer outState.mu.Unlock()
	return outState.op
}

// progress: where log lines go right now.
func progress() state.Progress {
	outState.mu.Lock()
	defer outState.mu.Unlock()
	switch {
	case outState.op != nil:
		return outState.op.p
	case outState.uiOwnsTerm:
		return discardProgress{}
	}
	return lineProgress{}
}

// opCtx: the running operation's context, or nil.
func opCtx() context.Context {
	if op := currentOp(); op != nil {
		return op.ctx
	}
	return nil
}

// opCancelled reports whether the running operation was cancelled.
func opCancelled() bool {
	ctx := opCtx()
	return ctx != nil && ctx.Err() != nil
}

// withOp runs fn as the one current operation, reporting to p and asking
// through ask.
func withOp(ctx context.Context, p state.Progress, ask func(context.Context, state.Prompt) (string, error), fn func() error) error {
	opMu.Lock()
	defer opMu.Unlock()
	if p == nil {
		p = discardProgress{}
	}
	outState.mu.Lock()
	outState.op = &operation{ctx: ctx, p: p, ask: ask}
	outState.mu.Unlock()
	defer func() {
		outState.mu.Lock()
		outState.op = nil
		outState.mu.Unlock()
	}()
	err := fn()
	if ctx.Err() != nil {
		return state.ErrCancelled
	}
	return err
}

func logf(format string, a ...any)  { progress().Info(fmt.Sprintf(format, a...)) }
func warnf(format string, a ...any) { progress().Warn(fmt.Sprintf(format, a...)) }
func stepf(format string, a ...any) { progress().Step(fmt.Sprintf(format, a...)) }

// rawOut: where the raw output of long commands goes (a rebuild's log, and
// the stderr of children that don't capture it).
func rawOut() io.Writer { return progress().Output() }

// sleepOp sleeps, returning early when the running operation is cancelled.
func sleepOp(d time.Duration) {
	ctx := opCtx()
	if ctx == nil {
		time.Sleep(d)
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// askUser puts a question to whoever drives the running operation; in line
// mode, the terminal.
func askUser(q state.Prompt) (string, error) {
	if op := currentOp(); op != nil && op.ask != nil {
		return op.ask(op.ctx, q)
	}
	if uiOwnsTerminal() {
		return "", errors.New("nothing can be asked outside a running plan")
	}
	return lineAsk(context.Background(), q)
}

// --- line mode ------------------------------------------------------------------

type lineProgress struct{}

func (lineProgress) Step(t string)     { fmt.Fprintf(os.Stderr, "==> %s\n", t) }
func (lineProgress) Info(l string)     { fmt.Fprintf(os.Stderr, "==> %s\n", l) }
func (lineProgress) Warn(l string)     { fmt.Fprintf(os.Stderr, "==> WARNING: %s\n", l) }
func (lineProgress) Output() io.Writer { return os.Stderr }

type discardProgress struct{}

func (discardProgress) Step(string)       {}
func (discardProgress) Info(string)       {}
func (discardProgress) Warn(string)       {}
func (discardProgress) Output() io.Writer { return io.Discard }

// lineAsk asks on the terminal. Hidden answers are never echoed.
func lineAsk(ctx context.Context, q state.Prompt) (string, error) {
	if !isTerminal() {
		return "", fmt.Errorf("this step has to ask for %s, so it needs an interactive terminal", strings.ToLower(q.Title))
	}
	fmt.Fprintf(os.Stderr, "\n  %s\n", q.Title)
	if q.Help != "" {
		fmt.Fprintf(os.Stderr, "%s\n", indent(q.Help, "    "))
	}
	for {
		if ctx.Err() != nil {
			return "", state.ErrCancelled
		}
		var s string
		if q.Hidden {
			b, err := readHidden("  " + q.Title + " (hidden): ")
			if err != nil {
				return "", err
			}
			s = strings.TrimSpace(string(b))
			wipe(b)
		} else {
			l, err := readLine("  " + q.Title + ": ")
			if errors.Is(err, io.EOF) {
				return "", state.ErrCancelled
			}
			if err != nil {
				return "", err
			}
			s = l
		}
		if s == "" && !q.Optional {
			fmt.Fprintln(os.Stderr, "  This needs an answer. Please try again.")
			continue
		}
		return s, nil
	}
}

// lineFrontend drives the backend from the plain terminal.
type lineFrontend struct{}

func (lineFrontend) RunInTerminal(cmd *exec.Cmd, why string) error {
	if why != "" {
		fmt.Fprintf(os.Stderr, "==> %s\n", why)
	}
	if cmd.Stdin == nil {
		cmd.Stdin = os.Stdin
	}
	if cmd.Stdout == nil {
		cmd.Stdout = os.Stdout
	}
	if cmd.Stderr == nil {
		cmd.Stderr = os.Stderr
	}
	return cmd.Run()
}

func (lineFrontend) Ask(ctx context.Context, q state.Prompt) (string, error) { return lineAsk(ctx, q) }
