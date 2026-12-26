package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/KleinDev0/NixOS/cli/state"
)

func fieldWord(s state.FieldState) string {
	switch s {
	case state.FieldOK:
		return "present"
	case state.FieldMissing:
		return "missing"
	case state.FieldPlaceholder:
		return "placeholder value"
	case state.FieldNotHidden:
		return "not hidden"
	case state.FieldUnknown:
		return "cannot tell"
	}
	return "not checked"
}

func fieldSentence(s state.FieldState) string {
	switch s {
	case state.FieldOK:
		return "It has a value, stored as a hidden field."
	case state.FieldMissing:
		return "No value. Hosts that use it can't be deployed until it has one."
	case state.FieldPlaceholder:
		return "Still a placeholder. Fine for a first deploy; replace it with the real value."
	case state.FieldNotHidden:
		return "Stored in a visible field in Proton Pass. Enter it again to hide it."
	case state.FieldUnknown:
		return "Unknown: several items share this title. Remove the extras in Proton Pass."
	}
	return "Not checked yet."
}

// certsFieldSentence is fieldSentence for a value only the Certs tab makes.
func certsFieldSentence(it *state.ItemAudit, s state.FieldState) string {
	switch s {
	case state.FieldMissing:
		return "No value. The Certs tab makes it."
	case state.FieldPlaceholder:
		return "Still a placeholder. The Certs tab makes the real value."
	case state.FieldNotHidden:
		host := "all"
		if len(it.UsedBy) == 1 {
			host = it.UsedBy[0]
		}
		return "Stored in a visible field in Proton Pass. To hide it, run: nixlxc secrets update " + host
	}
	return fieldSentence(s)
}

// missingFields: how many values the user still has to fill in, and the last
// missing one that the Certs tab makes ("" for none).
func (m *model) missingFields() (n int, certs string) {
	for i := range m.items {
		it := &m.items[i]
		for _, f := range it.Fields {
			switch {
			case f.State != state.FieldMissing || m.isSaving(it, f.Name):
			case f.FromCertsTab:
				certs = f.Name
			default:
				n++
			}
		}
	}
	return n, certs
}

func (m *model) itemCell(it *state.ItemAudit) cell {
	switch it.State {
	case state.ItemOK:
		if len(it.Fields) == 1 {
			return cell{lvGood, "its field is present"}
		}
		return cell{lvGood, fmt.Sprintf("all %d fields present", len(it.Fields))}
	case state.ItemMissing:
		return cell{lvBad, "the item does not exist"}
	case state.ItemDuplicate:
		n := len(it.DuplicateIDs)
		if n < 2 {
			return cell{lvWarn, "several items share this title"}
		}
		return cell{lvWarn, fmt.Sprintf("%d items share this title", n)}
	case state.ItemIssues:
		missing := 0
		for _, f := range it.Fields {
			if f.State == state.FieldMissing {
				missing++
			}
		}
		if missing > 0 {
			return cell{lvBad, fmt.Sprintf("%d of %d %s missing", missing, len(it.Fields), plural(len(it.Fields), "field", "fields"))}
		}
		return cell{lvWarn, "needs attention"}
	}
	if m.audit.loading {
		return cell{lvBusy, "checking"}
	}
	return cell{lvUnknown, "not checked"}
}

type secRow struct {
	item  int
	field int    // -1: the item itself
	stale string // a field the template does not use
}

func (m *model) isSaving(it *state.ItemAudit, field string) bool {
	return m.saving[[3]string{it.Vault, it.Item, field}]
}

type secretsTab struct {
	cur    int
	off    int
	detail int
}

func (m *model) secRows() []secRow {
	var rows []secRow
	for i, it := range m.items {
		rows = append(rows, secRow{item: i, field: -1})
		for j := range it.Fields {
			rows = append(rows, secRow{item: i, field: j})
		}
		for _, s := range it.Stale {
			rows = append(rows, secRow{item: i, field: -1, stale: s})
		}
	}
	return rows
}

func (m *model) multiVault() bool {
	v := ""
	for _, it := range m.items {
		if v != "" && it.Vault != v {
			return true
		}
		v = it.Vault
	}
	return false
}

func usedByText(it *state.ItemAudit) string {
	if it.Common {
		return "every host"
	}
	if len(it.UsedBy) == 0 {
		return "no host"
	}
	return strings.Join(it.UsedBy, ", ")
}

func (t *secretsTab) view(m *model, w, h int) []string {
	th := m.th
	sess := m.b.Session()
	login := th.mark(lvUnknown, "Proton Pass: not logged in", 0)
	if sess != state.NoRole {
		login = th.mark(lvGood, "Proton Pass: logged in as "+string(sess), 0)
	}
	out := []string{th.trunc(login, w)}
	if m.itemsErr != nil {
		return append(out, wrapIndent(th.glyph(lvBad, 0)+" ", "The secret templates could not be read: "+errText(m.itemsErr), w)...)
	}
	// What state the check is in.
	switch {
	case m.audit.loading:
		out = append(out, th.mark(lvBusy, "Checking every item in Proton Pass.", m.frame))
	case m.audit.err != nil:
		out = append(out, wrapIndent(th.glyph(lvBad, 0)+" ", th.bad.Render("The check failed: "+errText(m.audit.err)+" Press c to try again."), w)...)
	case sess == state.NoRole && !m.audit.have:
		out = append(out, wrapIndent(th.glyph(lvUnknown, 0)+" ", "Not checked yet. Press c to log in to Proton Pass and check.", w)...)
	case !m.audit.have:
		out = append(out, th.mark(lvUnknown, "Not checked yet. Press c to check every item.", 0))
	default:
		ok, miss, attn, total := 0, 0, 0, 0
		for _, it := range m.items {
			for _, f := range it.Fields {
				total++
				switch fieldLevel(f.State) {
				case lvGood:
					ok++
				case lvBad:
					miss++
				case lvWarn:
					attn++
				}
			}
			attn += len(it.Stale)
		}
		s := fmt.Sprintf("Checked %d %s: ", total, plural(total, "field", "fields")) +
			th.mark(lvGood, fmt.Sprintf("%d present", ok), 0) + "   " +
			th.mark(lvBad, fmt.Sprintf("%d missing", miss), 0) + "   " +
			th.mark(lvWarn, fmt.Sprintf("%d %s attention", attn, plural(attn, "needs", "need")), 0)
		out = append(out, th.trunc(s, w))
	}
	out = append(out, "")

	rows := m.secRows()
	if len(rows) == 0 {
		out = append(out, th.mark(lvUnknown, "No secret template reads anything from Proton Pass.", 0))
		return out
	}
	if t.cur >= len(rows) {
		t.cur = len(rows) - 1
	}
	cols := []column{
		{title: "Item and field", min: 14, max: 34, flex: true},
		{title: "State", min: 12, max: 30, flex: true},
		{title: "Used by", min: 8, max: 40, flex: true},
	}
	multi := m.multiVault()
	var trs [][]string
	for i, r := range rows {
		it := &m.items[r.item]
		var name, st, used string
		switch {
		case r.stale != "":
			name = "   " + r.stale
			st = th.mark(lvWarn, "not used by the template", 0)
		case r.field < 0:
			name = it.Item
			if multi && it.Vault != "" {
				name = it.Vault + " / " + it.Item
			}
			name = th.bold.Render(name)
			st = m.cellStr(m.itemCell(it))
			used = usedByText(it)
		default:
			f := it.Fields[r.field]
			name = "   " + f.Name
			l := fieldLevel(f.State)
			if f.State == state.FieldUnchecked && m.audit.loading {
				l = lvBusy
			}
			word := fieldWord(f.State)
			if m.isSaving(it, f.Name) {
				l, word = lvBusy, "saving"
			}
			st = th.mark(l, word, m.frame)
		}
		if i == t.cur {
			name = th.sel.Render(strings.TrimLeft(name, " "))
			if r.field >= 0 || r.stale != "" {
				name = "   " + name
			}
		}
		trs = append(trs, []string{name, st, th.dim.Render(used)})
	}
	r := rows[t.cur]
	return m.master(out, cols, trs, t.cur, &t.off, func(dw, _ int) []string { return t.detailLines(m, r, dw) }, &t.detail, w, h)
}

func (t *secretsTab) detailLines(m *model, r secRow, w int) []string {
	th := m.th
	it := &m.items[r.item]
	var l []string
	where := it.Item
	if it.Vault != "" {
		where = it.Vault + " / " + it.Item
	}
	switch {
	case r.stale != "":
		l = append(l, th.title.Render(r.stale)+th.dim.Render(" in "+where))
		l = append(l, wrapIndent(th.glyph(lvWarn, 0)+" ", "The template does not use this field. Remove it in Proton Pass if nothing else needs it.", w)...)
		return l
	case r.field >= 0:
		f := it.Fields[r.field]
		l = append(l, th.title.Render(f.Name)+th.dim.Render(" in "+where))
		says := fieldSentence(f.State)
		if f.FromCertsTab {
			says = certsFieldSentence(it, f.State)
		}
		l = append(l, wrapIndent(th.glyph(fieldLevel(f.State), 0)+" ", says, w)...)
		l = append(l, "")
		if f.What != "" {
			l = append(l, m.kv("What", f.What, w)...)
		}
		if f.GetIt != "" {
			l = append(l, m.kv("Get it", f.GetIt, w)...)
		}
		switch {
		case f.FromCertsTab:
			l = append(l, m.kv("", th.dim.Render("It has to match a certificate, so it can't be typed in. Press e to go to the Certs tab."), w)...)
		case f.CanGenerate:
			l = append(l, m.kv("", th.dim.Render("nixlxc can generate a random value."), w)...)
		}
		l = append(l, m.kv("Used by", usedByText(it), w)...)
	default:
		l = append(l, th.title.Render(where))
		c := m.itemCell(it)
		l = append(l, wrapIndent(th.glyph(c.l, m.frame)+" ", upperFirst(c.text)+".", w)...)
		l = append(l, "")
		if it.Service != "" {
			l = append(l, m.kv("Service", it.Service, w)...)
		}
		l = append(l, m.kv("Used by", usedByText(it), w)...)
		if it.Template != "" {
			l = append(l, m.kv("Template", it.Template, w)...)
		}
		var fs []string
		for _, f := range it.Fields {
			fs = append(fs, f.Name)
		}
		l = append(l, m.kv("Fields", strings.Join(fs, ", "), w)...)
		if len(it.DuplicateIDs) > 0 {
			l = append(l, m.kv("Item IDs", strings.Join(it.DuplicateIDs, ", "), w)...)
		}
	}
	if len(it.Issues) > 0 {
		l = append(l, "", th.bold.Render("What needs doing"))
		for _, s := range it.Issues {
			l = append(l, wrapIndent("  "+th.glyph(lvWarn, 0)+" ", s, w)...)
		}
	}
	if len(it.Notes) > 0 {
		l = append(l, "", th.bold.Render("Worth knowing"))
		for _, s := range it.Notes {
			l = append(l, wrapIndent("  "+th.dim.Render("-")+" ", s, w)...)
		}
	}
	return l
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func (t *secretsTab) hints(m *model) []hint {
	hs := []hint{{m.th.arrows(), "move"}}
	if m.b.Session() == state.NoRole {
		hs = append(hs, hint{"c", "log in and check"})
	} else {
		hs = append(hs, hint{"c", "check again"})
	}
	if m.audit.have {
		hs = append(hs, hint{"f", "fill in the next missing one"})
		rows := m.secRows()
		if t.cur < len(rows) && rows[t.cur].stale == "" {
			if r := rows[t.cur]; r.field >= 0 && !m.items[r.item].Fields[r.field].FromCertsTab {
				hs = append(hs, hint{"e", "change this field"})
			}
		}
	}
	if rows := m.secRows(); m.certsField(rows, t.cur) >= 0 {
		hs = append(hs, hint{"e", "go to the Certs tab"})
	}
	if m.b.Session() != state.NoRole {
		hs = append(hs, hint{"l", "log out"})
	}
	return hs
}

func hasValue(s state.FieldState) bool {
	return s == state.FieldOK || s == state.FieldPlaceholder || s == state.FieldNotHidden
}

func (t *secretsTab) key(m *model, k tea.KeyPressMsg) tea.Cmd {
	rows := m.secRows()
	switch k.String() {
	case "up":
		if t.cur > 0 {
			t.cur--
			t.detail = 0
		}
		return nil
	case "down":
		if t.cur < len(rows)-1 {
			t.cur++
			t.detail = 0
		}
		return nil
	case "home":
		t.cur, t.detail = 0, 0
		return nil
	case "end":
		t.cur, t.detail = max(0, len(rows)-1), 0
		return nil
	case "pgdown":
		t.detail += 5
		return nil
	case "pgup":
		t.detail = max(0, t.detail-5)
		return nil
	case "c", "r":
		if k.String() == "r" && m.b.Session() == state.NoRole {
			return m.refreshAll(true)
		}
		if m.audit.loading {
			return nil
		}
		return m.withRole(state.Viewer, "to check the items (this only reads)", func(m *model) tea.Cmd { return m.loadAudit() })
	case "l":
		if m.b.Session() == state.NoRole {
			return nil
		}
		if m.refuseWhileRunning() {
			return nil
		}
		b := m.b
		m.audit = source{gen: m.audit.gen + 1}
		return func() tea.Msg {
			b.Logout()
			var l localMsg
			l.inv, l.invErr = b.Inventory()
			l.settings, l.setErr = b.Settings()
			l.items, l.itemsErr = b.SecretsInventory()
			return loggedOutMsg{l}
		}
	case "f":
		if !m.audit.have {
			m.setFlash(lvUnknown, "Check the items first (press c).")
			return nil
		}
		// From the cursor on, then from the top.
		for i := range rows {
			n := (t.cur + i) % len(rows)
			r := rows[n]
			if r.field < 0 {
				continue
			}
			it := &m.items[r.item]
			if f := it.Fields[r.field]; f.State == state.FieldMissing && !f.FromCertsTab && !m.isSaving(it, f.Name) {
				return t.enter(m, n)
			}
		}
		if len(m.saving) > 0 {
			m.setFlash(lvBusy, "Nothing else is missing. The last values are still being saved.")
			return nil
		}
		if _, certs := m.missingFields(); certs != "" {
			m.setFlash(lvWarn, "Only "+certs+" is missing. The Certs tab makes it: press 5.")
			return nil
		}
		m.setFlash(lvGood, "Nothing is missing. Every field has a value.")
		return nil
	case "e", "enter":
		if f := m.certsField(rows, t.cur); f >= 0 {
			m.toCertsTab(m.items[rows[t.cur].item].Fields[f].Name)
			return nil
		}
		if !m.audit.have {
			m.setFlash(lvUnknown, "Check the items first (press c).")
			return nil
		}
		if t.cur >= len(rows) {
			return nil
		}
		r := rows[t.cur]
		it := m.items[r.item]
		if r.stale != "" {
			m.setFlash(lvUnknown, "The template does not use this field. Remove it in Proton Pass if nothing else needs it.")
			return nil
		}
		if it.State == state.ItemDuplicate {
			m.setFlash(lvWarn, "Several items share this title. Remove the extras in Proton Pass first.")
			return nil
		}
		if r.field < 0 {
			if len(it.Fields) != 1 {
				m.setFlash(lvUnknown, "Select a field, then press e.")
				return nil
			}
			return t.enter(m, t.cur+1)
		}
		return t.enter(m, t.cur)
	}
	return nil
}

// certsField: the field that row n stands for, if only the Certs tab can make
// it, or -1. An item's own row stands for its only field. With duplicates it
// is -1: those have to go first.
func (m *model) certsField(rows []secRow, n int) int {
	if n >= len(rows) || rows[n].stale != "" {
		return -1
	}
	it, f := &m.items[rows[n].item], rows[n].field
	if f < 0 && len(it.Fields) == 1 {
		f = 0
	}
	if f < 0 || !it.Fields[f].FromCertsTab || it.State == state.ItemDuplicate {
		return -1
	}
	return f
}

// toCertsTab goes to the step that makes the field's value, and says why.
func (m *model) toCertsTab(field string) {
	how := "Step 2 makes both."
	for i, s := range m.tls.Steps {
		if s.ID != state.TLSKeys {
			continue
		}
		m.certs.cur, m.certs.detail = i, 0
		if s.Done == state.Yes {
			how = "To replace both, press i."
		}
	}
	m.tab = TabCerts
	m.setFlash(lvUnknown, field+" has to match a certificate. "+how)
}

// enter moves to the field on row n and asks for its value. The login comes
// first: nothing is typed that could not be saved.
func (t *secretsTab) enter(m *model, n int) tea.Cmd {
	if m.running() {
		m.refuseWhileRunning()
		return nil
	}
	t.cur, t.detail = n, 0
	r := m.secRows()[n]
	it := m.items[r.item]
	if name := it.Fields[r.field].Name; m.isSaving(&it, name) {
		m.setFlash(lvBusy, name+" is still being saved.")
		return nil
	}
	target := entryTarget{vault: it.Vault, item: it.Item, template: it.Template, field: it.Fields[r.field], stale: it.Stale}
	return m.withRole(state.Editor, "to save values", func(m *model) tea.Cmd {
		m.pushModal(newSecretEntry(target))
		return nil
	})
}

type loggedOutMsg struct{ l localMsg }

func (m *model) secretsBadge() (string, level, string, string) {
	if !m.audit.have {
		if m.audit.loading {
			return "Secrets", lvBusy, "checking", ""
		}
		return "Secrets", lvUnknown, "not checked", ""
	}
	miss, attn, total := 0, 0, 0
	for _, it := range m.items {
		for _, f := range it.Fields {
			total++
			switch fieldLevel(f.State) {
			case lvBad:
				miss++
			case lvWarn:
				attn++
			}
		}
		attn += len(it.Stale)
	}
	switch {
	case miss > 0:
		return "Secrets", lvBad, fmt.Sprintf("%d missing", miss), itoa(miss)
	case attn > 0:
		return "Secrets", lvWarn, fmt.Sprintf("%d %s attention", attn, plural(attn, "needs", "need")), itoa(attn)
	}
	return "Secrets", lvGood, fmt.Sprintf("all %d present", total), ""
}
