package tui

import "strings"

// column of a table. Widths are in terminal cells.
type column struct {
	title string
	min   int // never narrower than this (0: the title's width)
	max   int // never wider than this (0: no limit)
	flex  bool
}

// natural widths: what each column wants, within its limits.
func naturalWidths(cols []column, rows [][]string) (widths, mins []int) {
	n := len(cols)
	widths = make([]int, n)
	mins = make([]int, n)
	for i, c := range cols {
		widths[i] = width(c.title)
		mins[i] = c.min
		if mins[i] == 0 {
			mins[i] = width(c.title)
		}
	}
	for _, r := range rows {
		for i := 0; i < n && i < len(r); i++ {
			if cw := width(r[i]); cw > widths[i] {
				widths[i] = cw
			}
		}
	}
	for i, c := range cols {
		if c.max > 0 && widths[i] > c.max {
			widths[i] = c.max
		}
		if widths[i] < mins[i] {
			widths[i] = mins[i]
		}
	}
	return widths, mins
}

func sum(xs []int) int {
	s := 0
	for _, x := range xs {
		s += x
	}
	return s
}

// tableWidth is how wide the table would like to be.
func tableWidth(cols []column, rows [][]string) int {
	w, _ := naturalWidths(cols, rows)
	return 2 + sum(w) + 2*(len(cols)-1)
}

// tableView renders a table with a cursor marker, keeping the cursor row
// visible. offset is the first visible row and is updated in place. It
// returns at most height lines.
func (t theme) tableView(cols []column, rows [][]string, w, height, cursor int, offset *int) []string {
	n := len(cols)
	widths, mins := naturalWidths(cols, rows)
	gap := 2
	total := func() int { return 2 + sum(widths) + gap*(n-1) }
	if total() > w {
		gap = 1
	}
	// Shrink the flexible column with the most room to spare until it fits.
	for total() > w {
		best := -1
		for i, c := range cols {
			if c.flex && widths[i] > mins[i] && (best < 0 || widths[i]-mins[i] > widths[best]-mins[best]) {
				best = i
			}
		}
		if best < 0 {
			break
		}
		widths[best]--
	}
	// Then any column, rightmost first, down to 3 cells.
	for total() > w {
		shrunk := false
		for i := n - 1; i >= 0 && total() > w; i-- {
			if widths[i] > 3 {
				widths[i]--
				shrunk = true
			}
		}
		if !shrunk {
			break
		}
	}

	line := func(cells []string) string {
		var b strings.Builder
		for i := 0; i < n; i++ {
			c := ""
			if i < len(cells) {
				c = cells[i]
			}
			if i == n-1 {
				b.WriteString(t.trunc(c, widths[i]))
			} else {
				b.WriteString(t.fit(c, widths[i]))
				b.WriteString(strings.Repeat(" ", gap))
			}
		}
		return b.String()
	}

	head := make([]string, n)
	for i, c := range cols {
		head[i] = t.dim.Render(c.title)
	}
	out := []string{t.trunc("  "+line(head), w)}
	vis := max(1, height-1)
	start := 0
	if offset != nil {
		if cursor < *offset {
			*offset = cursor
		}
		if cursor >= *offset+vis {
			*offset = cursor - vis + 1
		}
		if *offset > len(rows)-vis {
			*offset = max(0, len(rows)-vis)
		}
		if *offset < 0 {
			*offset = 0
		}
		start = *offset
	}
	for i := start; i < len(rows) && i < start+vis; i++ {
		prefix := "  "
		if i == cursor {
			prefix = t.cursorMark() + " "
		}
		out = append(out, t.trunc(prefix+line(rows[i]), w))
	}
	// Say so when rows are hidden above or below.
	if start > 0 || start+vis < len(rows) {
		ind := ""
		if start > 0 {
			ind += t.arrowUp() + " " + itoa(start) + " more"
		}
		if start+vis < len(rows) {
			if ind != "" {
				ind += "  "
			}
			ind += t.arrowDown() + " " + itoa(len(rows)-start-vis) + " more"
		}
		hw := width(out[0])
		ind = t.dim.Render(ind)
		if hw+2+width(ind) <= w {
			out[0] = out[0] + strings.Repeat(" ", w-hw-width(ind)) + ind
		}
	}
	return out
}

// split decides the table's width and the detail pane's beside it: the
// table gets what it wants, the details at least minDetail.
func split(w, natural, minDetail int) (tw, dw int) {
	tw = min(natural, w-minDetail-3)
	tw = max(tw, w/2)
	return tw, w - tw - 3
}

// master lays out a table with the selected row's details: beside it on a
// wide terminal, under it otherwise. out holds the lines above the table.
// detail gets the size of the panel its lines are shown in.
func (m *model) master(out []string, cols []column, rows [][]string, cur int, off *int, detail func(w, h int) []string, doff *int, w, h int) []string {
	return m.masterLayout(out, cols, rows, cur, off, detail, doff, w, h, w >= 120 && tableWidth(cols, rows) <= w-47)
}

func (m *model) masterLayout(out []string, cols []column, rows [][]string, cur int, off *int, detail func(w, h int) []string, doff *int, w, h int, beside bool) []string {
	th := m.th
	remaining := h - len(out)
	if beside {
		tw, dw := split(w, tableWidth(cols, rows), 44)
		table := th.tableView(cols, rows, tw, remaining, cur, off)
		d := scrollDetail(th, detail(dw, remaining), doff, remaining)
		return append(out, th.sideBySide(table, tw, d, dw, remaining)...)
	}
	tableH := min(len(rows)+1, max(4, remaining-max(8, remaining*40/100)))
	out = append(out, th.tableView(cols, rows, w, tableH, cur, off)...)
	out = append(out, th.hline(w))
	return append(out, scrollDetail(th, detail(w, h-len(out)), doff, h-len(out))...)
}
