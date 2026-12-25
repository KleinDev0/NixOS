package main

// Terminal interaction: line prompts, confirmations, hidden prompts and
// numbered lists. All prompts and menus go to stderr; stdout stays clean.

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/term"
)

var stdinReader = bufio.NewReader(os.Stdin)

// errQuit: the user typed q at a menu.
var errQuit = errors.New("quit")

func isTerminal() bool { return term.IsTerminal(int(os.Stdin.Fd())) }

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

// parseSelection turns "1 3", "1,3", "2-4" or (if allowAll) "a"/"all" into
// zero-based indices into a list of n choices, without duplicates, in the
// order given.
func parseSelection(in string, n int, allowAll bool) ([]int, error) {
	in = strings.TrimSpace(in)
	if in == "" {
		return nil, errors.New("nothing selected")
	}
	if allowAll && (strings.EqualFold(in, "a") || strings.EqualFold(in, "all")) {
		out := make([]int, n)
		for i := range out {
			out[i] = i
		}
		return out, nil
	}
	seen := map[int]bool{}
	var out []int
	add := func(i int) {
		if !seen[i] {
			seen[i] = true
			out = append(out, i)
		}
	}
	for _, tok := range strings.FieldsFunc(in, func(r rune) bool { return r == ' ' || r == ',' || r == '\t' }) {
		lo, hi, isRange := strings.Cut(tok, "-")
		a, err1 := strconv.Atoi(lo)
		b := a
		var err2 error
		if isRange {
			b, err2 = strconv.Atoi(hi)
		}
		if err1 != nil || err2 != nil || a < 1 || b > n || a > b || strings.HasPrefix(lo, "+") || strings.HasPrefix(hi, "+") {
			return nil, fmt.Errorf("'%s' isn't one of the numbers in the list (1 to %d)", printable(tok), n)
		}
		for i := a; i <= b; i++ {
			add(i - 1)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("nothing selected")
	}
	return out, nil
}

// parseChoice parses a single menu answer. Empty means back (-1), q means quit.
func parseChoice(in string, n int) (int, error) {
	in = strings.TrimSpace(in)
	switch {
	case in == "":
		return -1, nil
	case strings.EqualFold(in, "q"):
		return -1, errQuit
	}
	sel, err := parseSelection(in, n, false)
	if err != nil {
		return 0, err
	}
	if len(sel) != 1 {
		return 0, errors.New("please enter just one number")
	}
	return sel[0], nil
}

// item is one line in a numbered list. Disabled items are shown with "-"
// and can't be chosen.
type item struct {
	label    string
	detail   string
	disabled bool
}

// printList prints the items and returns, for each shown number, the index
// into items it stands for.
func printList(items []item) []int {
	var nums []int
	w := 0
	for _, it := range items {
		if len(it.label) > w {
			w = len(it.label)
		}
	}
	for i, it := range items {
		mark := "-"
		if !it.disabled {
			nums = append(nums, i)
			mark = strconv.Itoa(len(nums)) + ")"
		}
		fmt.Fprintf(os.Stderr, "    %-4s %-*s  %s\n", mark, w, it.label, it.detail)
	}
	return nums
}

const noTerminalMenu = "the menu needs an interactive terminal. Pass arguments instead (see: nixlxc help)"

// choicePrompt: the input line under a list. onEnter says what pressing
// Enter alone does ("go back", "use pve1"); empty leaves it out.
func choicePrompt(what, onEnter string) string {
	if onEnter == "" {
		return "  " + what + ", or q to quit: "
	}
	return "  " + what + ", press Enter to " + onEnter + ", or q to quit: "
}

// pickOne shows a list and returns the chosen index into items, or -1 when
// the user pressed Enter alone. onEnter describes what that does in the
// prompt ("go back", "use pve1"); empty leaves it out. q returns errQuit.
func pickOne(title string, items []item, onEnter string) (int, error) {
	if !isTerminal() {
		return -1, errors.New(noTerminalMenu)
	}
	for {
		fmt.Fprintf(os.Stderr, "\n  %s\n\n", title)
		nums := printList(items)
		fmt.Fprintln(os.Stderr)
		if len(nums) == 0 {
			return -1, nil
		}
		ans, err := readLine(choicePrompt("Enter a number", onEnter))
		if err != nil {
			return -1, errQuit
		}
		i, err := parseChoice(ans, len(nums))
		if err == errQuit {
			return -1, errQuit
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "  %v\n", err)
			continue
		}
		if i < 0 {
			return -1, nil
		}
		return nums[i], nil
	}
}

// pickMany shows a list and returns the chosen indices into items, or nil
// when the user pressed Enter (back).
func pickMany(title string, items []item) ([]int, error) {
	if !isTerminal() {
		return nil, errors.New(noTerminalMenu)
	}
	for {
		fmt.Fprintf(os.Stderr, "\n  %s\n\n", title)
		nums := printList(items)
		fmt.Fprintln(os.Stderr)
		if len(nums) == 0 {
			return nil, nil
		}
		fmt.Fprintln(os.Stderr, "  You can pick several, like \"1 3\" or \"1-3\", or type \"a\" for all of them.")
		ans, err := readLine(choicePrompt("Enter your choice", "go back"))
		if err != nil || strings.EqualFold(ans, "q") {
			return nil, errQuit
		}
		if ans == "" {
			return nil, nil
		}
		sel, err := parseSelection(ans, len(nums), true)
		if err != nil {
			fmt.Fprintf(os.Stderr, "  %v\n", err)
			continue
		}
		out := make([]int, len(sel))
		for k, s := range sel {
			out[k] = nums[s]
		}
		return out, nil
	}
}
