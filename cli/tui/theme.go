package tui

import (
	"image/color"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// level is the one scale every status in the UI is put on. Each level has its
// own glyph and colour, so the state is readable without colour too.
type level int

const (
	lvUnknown level = iota // not checked yet, or could not be told: dim ·
	lvGood                 // green ✓
	lvWarn                 // needs attention: orange !
	lvBad                  // wrong or missing: red ✗
	lvBusy                 // in progress: spinner
)

// rank orders levels for "the worst of these" summaries.
func (l level) rank() int {
	switch l {
	case lvGood:
		return 0
	case lvUnknown:
		return 1
	case lvBusy:
		return 2
	case lvWarn:
		return 3
	case lvBad:
		return 4
	}
	return 0
}

func worst(ls ...level) level {
	w := lvGood
	for _, l := range ls {
		if l.rank() > w.rank() {
			w = l
		}
	}
	return w
}

type theme struct {
	ascii   bool
	noColor bool
	frames  []string

	good, warn, bad, dim, accent, bold, title, sel, keyStyle, rule, tabOn, tabOff, danger lipgloss.Style
}

func newTheme(ascii, noColor, dark bool) theme {
	t := theme{ascii: ascii, noColor: noColor}
	if ascii {
		t.frames = []string{"|", "/", "-", "\\"}
	} else {
		t.frames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
	}
	s := lipgloss.NewStyle
	t.bold = s().Bold(true)
	t.title = s().Bold(true)
	t.tabOn = s().Bold(true).Underline(true)
	t.tabOff = s()
	if noColor {
		t.good, t.warn, t.bad, t.dim, t.accent = s(), s(), s(), s(), s()
		t.sel = s().Bold(true)
		t.keyStyle = s().Bold(true)
		t.rule = s()
		t.danger = s().Bold(true)
		return t
	}
	pick := func(light, darkc string) color.Color {
		if dark {
			return lipgloss.Color(darkc)
		}
		return lipgloss.Color(light)
	}
	t.good = s().Foreground(pick("#008700", "#5FD75F"))
	t.warn = s().Foreground(pick("#AF5F00", "#FFAF00"))
	t.bad = s().Foreground(pick("#D70000", "#FF5F5F"))
	t.dim = s().Foreground(pick("#767676", "#8A8A8A"))
	t.accent = s().Foreground(pick("#005FD7", "#87AFFF"))
	t.sel = s().Bold(true).Foreground(pick("#005FD7", "#87AFFF"))
	t.keyStyle = s().Bold(true).Foreground(pick("#005FD7", "#87AFFF"))
	t.rule = s().Foreground(pick("#BCBCBC", "#4E4E4E"))
	t.danger = s().Bold(true).Foreground(pick("#D70000", "#FF5F5F"))
	t.title = t.title.Foreground(pick("#000000", "#FFFFFF"))
	t.tabOn = t.tabOn.Foreground(pick("#005FD7", "#87AFFF"))
	return t
}

func (t theme) style(l level) lipgloss.Style {
	switch l {
	case lvGood:
		return t.good
	case lvWarn, lvBusy:
		return t.warn
	case lvBad:
		return t.bad
	}
	return t.dim
}

// glyph is the bare symbol for a level, already coloured.
func (t theme) glyph(l level, frame int) string {
	var g string
	switch l {
	case lvGood:
		g = "✓"
		if t.ascii {
			g = "+"
		}
	case lvWarn:
		g = "!"
	case lvBad:
		g = "✗"
		if t.ascii {
			g = "x"
		}
	case lvBusy:
		g = t.frames[frame%len(t.frames)]
		return t.accent.Render(g)
	default:
		g = "·"
		if t.ascii {
			g = "?"
		}
	}
	return t.style(l).Render(g)
}

// mark is a glyph followed by a word or two, both in the level's colour.
func (t theme) mark(l level, text string, frame int) string {
	if text == "" {
		return t.glyph(l, frame)
	}
	st := t.style(l)
	if l == lvBusy {
		st = t.dim
	}
	return t.glyph(l, frame) + " " + st.Render(text)
}

func (t theme) ellipsis() string {
	if t.ascii {
		return "~"
	}
	return "…"
}

func (t theme) hline(n int) string {
	if n <= 0 {
		return ""
	}
	c := "─"
	if t.ascii {
		c = "-"
	}
	return t.rule.Render(strings.Repeat(c, n))
}

func (t theme) vbar() string {
	if t.ascii {
		return t.rule.Render("|")
	}
	return t.rule.Render("│")
}

func (t theme) cursorMark() string {
	if t.ascii {
		return t.sel.Render(">")
	}
	return t.sel.Render("›")
}

func (t theme) arrowUp() string {
	if t.ascii {
		return "up"
	}
	return "↑"
}

func (t theme) arrowDown() string {
	if t.ascii {
		return "down"
	}
	return "↓"
}

// --- text helpers ---------------------------------------------------------

func width(s string) int { return lipgloss.Width(s) }

// fit truncates s (which may carry styles) to w cells with an ellipsis and
// pads it with spaces to exactly w cells.
func (t theme) fit(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if width(s) > w {
		s = ansi.Truncate(s, w, t.ellipsis())
	}
	if d := w - width(s); d > 0 {
		s += strings.Repeat(" ", d)
	}
	return s
}

// trunc only truncates.
func (t theme) trunc(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if width(s) > w {
		return ansi.Truncate(s, w, t.ellipsis())
	}
	return s
}

// wrap word-wraps s to w cells and returns the lines.
func wrapLines(s string, w int) []string {
	if w < 4 {
		w = 4
	}
	var out []string
	for _, para := range strings.Split(s, "\n") {
		if para == "" {
			out = append(out, "")
			continue
		}
		out = append(out, strings.Split(lipgloss.Wrap(para, w, " "), "\n")...)
	}
	return out
}

// wrapIndent wraps s to w cells with a hanging indent of the given prefix
// width for continuation lines.
func wrapIndent(first string, s string, w int) []string {
	pw := width(first)
	lines := wrapLines(s, w-pw)
	pad := strings.Repeat(" ", pw)
	for i := range lines {
		if i == 0 {
			lines[i] = first + lines[i]
		} else {
			lines[i] = pad + lines[i]
		}
	}
	return lines
}

// block makes lines exactly h tall (clipping or padding) and each line exactly
// w wide.
func (t theme) block(lines []string, w, h int) []string {
	out := make([]string, 0, h)
	for i := 0; i < h; i++ {
		l := ""
		if i < len(lines) {
			l = lines[i]
		}
		out = append(out, t.fit(l, w))
	}
	return out
}

// sideBySide joins two equally tall blocks with a vertical rule.
func (t theme) sideBySide(left []string, lw int, right []string, rw int, h int) []string {
	l := t.block(left, lw, h)
	r := t.block(right, rw, h)
	out := make([]string, h)
	for i := range out {
		out[i] = l[i] + " " + t.vbar() + " " + r[i]
	}
	return out
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// arrows names the up and down keys together.
func (t theme) arrows() string {
	if t.ascii {
		return "up/down"
	}
	return "↑↓"
}

// scrollKeys names the keys that scroll, see model.scrollKey.
func (t theme) scrollKeys() string { return "shift+" + t.arrows() }

// wrapHelp wraps instructions that may hold commands. A line indented by
// two or more spaces is preformatted (a command, usually): it is only
// broken at spaces, and every broken line ends in " \" so that what is
// copied still runs in a shell. Other lines wrap as usual.
func wrapHelp(s string, w int) []string {
	if w < 8 {
		w = 8
	}
	var out []string
	for _, line := range strings.Split(s, "\n") {
		trimmed := strings.TrimLeft(line, " ")
		ind := len(line) - len(trimmed)
		if ind < 2 || width(line) <= w {
			out = append(out, wrapLines(line, w)...)
			continue
		}
		pad := strings.Repeat(" ", ind)
		cur := pad
		for _, word := range strings.Fields(trimmed) {
			if strings.TrimSpace(cur) != "" && width(cur)+1+width(word)+2 > w {
				out = append(out, cur+" \\")
				cur = pad + "  "
			}
			if strings.TrimSpace(cur) != "" {
				cur += " "
			}
			cur += word
		}
		out = append(out, cur)
	}
	return out
}
