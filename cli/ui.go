package main

// Line-mode terminal interaction: line prompts, y/N confirmations and hidden
// prompts. They all go to stderr; stdout stays clean. The full-screen
// dashboard (package tui) has its own.

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"golang.org/x/term"
)

var stdinReader = bufio.NewReader(os.Stdin)

func isTerminal() bool { return term.IsTerminal(int(os.Stdin.Fd())) }

// dashboardPossible: both ends of the terminal are a terminal, so the
// full-screen dashboard can run.
func dashboardPossible() bool { return isTerminal() && term.IsTerminal(int(os.Stdout.Fd())) }

// readLine prints prompt and returns the trimmed line. EOF counts as an empty
// answer so piped input can't loop forever.
func readLine(prompt string) (string, error) {
	fmt.Fprint(os.Stderr, prompt)
	s, err := stdinReader.ReadString('\n')
	if err != nil && !(errors.Is(err, io.EOF) && s != "") {
		if errors.Is(err, io.EOF) {
			fmt.Fprintln(os.Stderr)
			return "", io.EOF
		}
		return "", err
	}
	return strings.TrimSpace(s), nil
}

var reYes = regexp.MustCompile(`^[Yy]([Ee][Ss])?$`)

// confirm asks a yes/no question. Only y/yes is yes.
func confirm(q string) bool {
	ans, err := readLine(q + " [y/N] ")
	return err == nil && reYes.MatchString(ans)
}

// readHidden reads one line without echo. It refuses to run without a
// terminal: secrets are never read from a pipe or a file.
func readHidden(prompt string) ([]byte, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return nil, errors.New("this step asks for a hidden value, so it needs an interactive terminal")
	}
	fmt.Fprint(os.Stderr, prompt)
	b, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return nil, err
	}
	return b, nil
}

func wipe(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
