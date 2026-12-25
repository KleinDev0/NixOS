package main

// A minimal terminal screen for the dashboard's end-to-end tests. The pty
// stream of a full-screen UI is diff-rendered (cursor moves, partial line
// erases, repeated characters, scroll regions), so the text on screen can
// only be told by replaying it. This understands the sequences Bubble
// Tea's renderer writes and ignores everything else (colours, modes,
// queries, titles).

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

type vscreen struct {
	w, h      int
	main, alt [][]rune
	cells     *[][]rune // the buffer in use
	altOn     bool
	x, y      int
	sx, sy    int // saved cursor
	top, bot  int // scroll region, inclusive
	last      rune
	pending   []byte // an incomplete sequence or rune at the end of a chunk
	wrapNext  bool
}

func newVScreen(w, h int) *vscreen {
	s := &vscreen{w: w, h: h, bot: h - 1}
	s.main, s.alt = blank(w, h), blank(w, h)
	s.cells = &s.main
	return s
}

func blank(w, h int) [][]rune {
	b := make([][]rune, h)
	for i := range b {
		b[i] = []rune(strings.Repeat(" ", w))
	}
	return b
}

// text: the screen as lines, trailing spaces removed.
func (s *vscreen) text() string {
	var out []string
	for _, l := range *s.cells {
		out = append(out, strings.TrimRight(string(l), " "))
	}
	return strings.Join(out, "\n")
}

func (s *vscreen) clamp() {
	s.x = min(max(s.x, 0), s.w-1)
	s.y = min(max(s.y, 0), s.h-1)
}

func (s *vscreen) scrollUp(n int) {
	c := *s.cells
	for ; n > 0; n-- {
		copy(c[s.top:s.bot], c[s.top+1:s.bot+1])
		c[s.bot] = []rune(strings.Repeat(" ", s.w))
	}
}

func (s *vscreen) scrollDown(n int) {
	c := *s.cells
	for ; n > 0; n-- {
		copy(c[s.top+1:s.bot+1], c[s.top:s.bot])
		c[s.top] = []rune(strings.Repeat(" ", s.w))
	}
}

func (s *vscreen) lineFeed() {
	if s.y == s.bot {
		s.scrollUp(1)
	} else if s.y < s.h-1 {
		s.y++
	}
}

func (s *vscreen) put(r rune) {
	if s.wrapNext {
		s.x = 0
		s.lineFeed()
		s.wrapNext = false
	}
	(*s.cells)[s.y][s.x] = r
	s.last = r
	if s.x == s.w-1 {
		s.wrapNext = true
	} else {
		s.x++
	}
}

func (s *vscreen) eraseLine(from, to int) {
	for i := max(from, 0); i <= min(to, s.w-1); i++ {
		(*s.cells)[s.y][i] = ' '
	}
}

func (s *vscreen) setAlt(on bool) {
	if on == s.altOn {
		return
	}
	s.altOn = on
	if on {
		s.alt = blank(s.w, s.h)
		s.cells = &s.alt
	} else {
		s.cells = &s.main
	}
}

// write replays a chunk of output.
func (s *vscreen) write(b []byte) {
	b = append(s.pending, b...)
	s.pending = nil
	i := 0
	for i < len(b) {
		c := b[i]
		switch {
		case c == 0x1b:
			n, ok := s.escape(b[i:])
			if !ok {
				s.pending = append([]byte(nil), b[i:]...)
				return
			}
			i += n
			continue
		case c == '\r':
			s.x, s.wrapNext = 0, false
		case c == '\n', c == 0x0b, c == 0x0c:
			s.wrapNext = false
			s.lineFeed()
		case c == '\b':
			if s.x > 0 {
				s.x--
			}
			s.wrapNext = false
		case c == '\t':
			s.x = min((s.x/8+1)*8, s.w-1)
		case c < 0x20 || c == 0x7f:
		default:
			r, n := utf8.DecodeRune(b[i:])
			if r == utf8.RuneError && n == 1 && !utf8.FullRune(b[i:]) {
				s.pending = append([]byte(nil), b[i:]...)
				return
			}
			s.put(r)
			i += n
			continue
		}
		i++
	}
}

// escape handles one escape sequence at the start of b and returns its
// length; ok is false when it is not complete yet.
func (s *vscreen) escape(b []byte) (int, bool) {
	if len(b) < 2 {
		return 0, false
	}
	switch b[1] {
	case '[':
		return s.csi(b)
	case ']', 'P', '_', '^', 'X': // OSC, DCS, APC, PM, SOS: up to BEL or ST
		for j := 2; j < len(b); j++ {
			if b[j] == 0x07 {
				return j + 1, true
			}
			if b[j] == 0x1b && j+1 < len(b) && b[j+1] == '\\' {
				return j + 2, true
			}
		}
		return 0, false
	case '7':
		s.sx, s.sy = s.x, s.y
	case '8':
		s.x, s.y = s.sx, s.sy
	case 'M':
		if s.y == s.top {
			s.scrollDown(1)
		} else if s.y > 0 {
			s.y--
		}
	case 'D':
		s.lineFeed()
	case 'E':
		s.x = 0
		s.lineFeed()
	case '(', ')', '*', '+', '#', ' ', '%':
		if len(b) < 3 {
			return 0, false
		}
		return 3, true
	}
	s.wrapNext = false
	return 2, true
}

func (s *vscreen) csi(b []byte) (int, bool) {
	j := 2
	for j < len(b) && (b[j] < 0x40 || b[j] > 0x7e) {
		j++
	}
	if j >= len(b) {
		return 0, false
	}
	final := b[j]
	body := string(b[2:j])
	private := ""
	if body != "" && strings.ContainsRune("?<>=", rune(body[0])) {
		private, body = body[:1], body[1:]
	}
	var ps []int
	for _, p := range strings.Split(body, ";") {
		p, _, _ = strings.Cut(p, ":")
		n, _ := strconv.Atoi(strings.TrimRight(p, " $\"'"))
		ps = append(ps, n)
	}
	arg := func(i, def int) int {
		if i < len(ps) && ps[i] > 0 {
			return ps[i]
		}
		return def
	}
	if private == "?" {
		if final == 'h' || final == 'l' {
			for _, p := range ps {
				if p == 1049 || p == 1047 || p == 47 {
					s.setAlt(final == 'h')
				}
			}
		}
		return j + 1, true
	}
	if private != "" || strings.ContainsAny(body, "$\"' ") {
		return j + 1, true
	}
	s.wrapNext = false
	switch final {
	case 'A':
		s.y -= arg(0, 1)
	case 'B', 'e':
		s.y += arg(0, 1)
	case 'C', 'a':
		s.x += arg(0, 1)
	case 'D':
		s.x -= arg(0, 1)
	case 'E':
		s.x, s.y = 0, s.y+arg(0, 1)
	case 'F':
		s.x, s.y = 0, s.y-arg(0, 1)
	case 'G', '`':
		s.x = arg(0, 1) - 1
	case 'd':
		s.y = arg(0, 1) - 1
	case 'H', 'f':
		s.y, s.x = arg(0, 1)-1, arg(1, 1)-1
	case 'I':
		for n := arg(0, 1); n > 0; n-- {
			s.x = min((s.x/8+1)*8, s.w-1)
		}
	case 'Z':
		for n := arg(0, 1); n > 0; n-- {
			s.x = max(((s.x-1)/8)*8, 0)
		}
	case 'J':
		switch arg(0, 0) {
		case 0:
			s.eraseLine(s.x, s.w-1)
			for y := s.y + 1; y < s.h; y++ {
				(*s.cells)[y] = []rune(strings.Repeat(" ", s.w))
			}
		case 1:
			s.eraseLine(0, s.x)
			for y := 0; y < s.y; y++ {
				(*s.cells)[y] = []rune(strings.Repeat(" ", s.w))
			}
		default:
			*s.cells = blank(s.w, s.h)
		}
	case 'K':
		switch arg(0, 0) {
		case 0:
			s.eraseLine(s.x, s.w-1)
		case 1:
			s.eraseLine(0, s.x)
		default:
			s.eraseLine(0, s.w-1)
		}
	case 'X':
		s.eraseLine(s.x, s.x+arg(0, 1)-1)
	case '@':
		l := (*s.cells)[s.y]
		n := min(arg(0, 1), s.w-s.x)
		copy(l[s.x+n:], l[s.x:s.w-n])
		for i := s.x; i < s.x+n; i++ {
			l[i] = ' '
		}
	case 'P':
		l := (*s.cells)[s.y]
		n := min(arg(0, 1), s.w-s.x)
		copy(l[s.x:], l[s.x+n:])
		for i := s.w - n; i < s.w; i++ {
			l[i] = ' '
		}
	case 'L', 'M':
		if s.y < s.top || s.y > s.bot {
			break
		}
		top := s.top
		s.top = s.y
		if final == 'L' {
			s.scrollDown(arg(0, 1))
		} else {
			s.scrollUp(arg(0, 1))
		}
		s.top = top
		s.x = 0
	case 'S':
		s.scrollUp(arg(0, 1))
	case 'T':
		s.scrollDown(arg(0, 1))
	case 'r':
		s.top, s.bot = arg(0, 1)-1, arg(1, s.h)-1
		if s.top >= s.bot || s.bot >= s.h {
			s.top, s.bot = 0, s.h-1
		}
		s.x, s.y = 0, 0
	case 'b':
		for n := arg(0, 1); n > 0; n-- {
			s.put(s.last)
		}
	case 's':
		s.sx, s.sy = s.x, s.y
	case 'u':
		s.x, s.y = s.sx, s.sy
	}
	s.clamp()
	return j + 1, true
}
