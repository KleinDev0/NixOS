package main

// Audit, fill or replace the Proton Pass items the secret templates use.
// Port of set-secrets.sh. Item and field names come from the templates, so
// they always match what a deploy reads.
//
// Writes re-create the item (new item first, then the old one is deleted
// after confirmation), because `pass-cli item update --field NAME=VALUE`
// only takes values as command-line arguments. Values reach pass-cli as JSON
// on stdin.

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/KleinDev0/NixOS/cli/tui"
)

var placeholders = []string{"none"}

const (
	stOK        = "OK"
	stMissing   = "MISSING"
	stDuplicate = "DUPLICATE"
	stIssues    = "ISSUES"
)

type itemAudit struct {
	t       *Template
	state   string
	ids     []string
	oldID   string
	share   string            // the share ID of oldID
	need    []string          // fields missing or empty (field names)
	current map[string]string // field name -> current value
	field   map[string]string // field name -> OK / missing / empty / placeholder
	issues  []string
	notes   []string
	// Structured findings for the UI (never values).
	notHidden   map[string]string // field name -> its stored kind
	stale       []string
	metaUnknown bool
	placeholder map[string]string // field name -> the placeholder
}

// auditItem: port of audit_service.
func auditItem(p *PassSession, t *Template) (*itemAudit, error) {
	list, err := p.listItems(t.Vault)
	if err != nil {
		return nil, err
	}
	return auditListed(p, t, list)
}

// auditAll audits every template's item, listing each vault only once. each
// is called before every item and may stop the audit.
func auditAll(p *PassSession, ts []*Template, each func() error) ([]*itemAudit, error) {
	lists := map[string][]byte{}
	var out []*itemAudit
	for _, t := range ts {
		if err := each(); err != nil {
			return nil, err
		}
		if lists[t.Vault] == nil {
			l, err := p.listItems(t.Vault)
			if err != nil {
				return nil, err
			}
			lists[t.Vault] = l
		}
		a, err := auditListed(p, t, lists[t.Vault])
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// auditListed audits an item, given its vault's item list.
func auditListed(p *PassSession, t *Template, list []byte) (*itemAudit, error) {
	a := &itemAudit{t: t, state: stOK, current: map[string]string{}, field: map[string]string{}, notHidden: map[string]string{}, placeholder: map[string]string{}}
	ids, err := parseItemIDs(list, t.Item)
	if err != nil {
		return nil, err
	}
	a.ids = ids
	switch {
	case len(ids) == 0:
		a.state = stMissing
		for _, f := range t.Fields {
			a.need = append(a.need, f.Name)
			a.field[f.Name] = "MISSING"
		}
		return a, nil
	case len(ids) > 1:
		a.state = stDuplicate
		for _, f := range t.Fields {
			a.field[f.Name] = "?"
		}
		return a, nil
	}
	a.oldID = ids[0]
	a.share = shareIDFromItems(list, a.oldID)
	// The item says which fields it has, so only those are read.
	meta := p.itemFieldMeta(t.Vault, t.Item)
	has := map[string]bool{}
	for _, m := range meta {
		has[m.name] = true
	}
	var names []string
	for _, f := range t.Fields {
		if len(meta) == 0 || has[f.Name] {
			names = append(names, f.Name)
		}
	}
	vals := p.readFields(t.Vault, t.Item, names)
	for _, f := range t.Fields {
		v := vals[f.Name]
		if v == "" {
			a.need = append(a.need, f.Name)
			a.issues = append(a.issues, f.Name+": missing or empty")
			a.field[f.Name] = "missing or empty"
			continue
		}
		a.current[f.Name] = v
		a.field[f.Name] = "OK"
		for _, ph := range placeholders {
			if v == ph {
				a.field[f.Name] = "placeholder"
				a.placeholder[f.Name] = ph
				a.notes = append(a.notes, fmt.Sprintf("%s: placeholder '%s' (fine for a first deploy; set the real value later)", f.Name, ph))
			}
		}
	}
	if len(meta) == 0 {
		a.metaUnknown = true
		a.notes = append(a.notes, "field types / stale fields: not checked (item view JSON not understood)")
	} else {
		inTmpl := map[string]bool{}
		for _, f := range t.Fields {
			inTmpl[f.Name] = true
			for _, m := range meta {
				if m.name == f.Name {
					if m.kind != "" && m.kind != "hidden" {
						a.notHidden[f.Name] = printable(m.kind)
						a.issues = append(a.issues, fmt.Sprintf("%s: stored as '%s', not hidden (value visible in the app). Re-store with update", f.Name, printable(m.kind)))
					}
					break
				}
			}
		}
		var stale []string
		for _, m := range meta {
			if !inTmpl[m.name] {
				stale = append(stale, printable(m.name))
			}
		}
		if len(stale) > 0 {
			a.stale = stale
			a.issues = append(a.issues, "stale fields not in the template: "+strings.Join(stale, " ")+" (update drops them)")
		}
	}
	if len(a.issues) > 0 {
		a.state = stIssues
	}
	return a, nil
}

// printAudit: one row per expected field, then the item's issues and notes.
func printAudit(audits []*itemAudit) {
	fmt.Fprintf(os.Stderr, "\n    %-28s %-28s %s\n", "Item (vault/title)", "Field", "Status")
	fmt.Fprintf(os.Stderr, "    %-28s %-28s %s\n", strings.Repeat("-", 18), strings.Repeat("-", 5), strings.Repeat("-", 6))
	for _, a := range audits {
		ref := a.t.Ref()
		for i, f := range a.t.Fields {
			col := ""
			if i == 0 {
				col = ref
			}
			fmt.Fprintf(os.Stderr, "    %-28s %-28s %s\n", col, f.Name, a.field[f.Name])
		}
		switch a.state {
		case stMissing:
			fmt.Fprintf(os.Stderr, "    %-28s   - the item does not exist yet\n", "")
		case stDuplicate:
			fmt.Fprintf(os.Stderr, "    %-28s   - DUPLICATE: %d items share this title, deploys pick one at random.\n", "", len(a.ids))
			fmt.Fprintf(os.Stderr, "    %-28s     Delete the extras in Proton Pass (IDs: %s), then re-run.\n", "", strings.Join(a.ids, " "))
		}
		for _, s := range a.issues {
			if !strings.HasSuffix(s, ": missing or empty") {
				fmt.Fprintf(os.Stderr, "    %-28s   - %s\n", "", s)
			}
		}
		for _, s := range a.notes {
			fmt.Fprintf(os.Stderr, "    %-28s   · %s\n", "", s)
		}
	}
	fmt.Fprintln(os.Stderr)
}

// promptValue: hidden prompt, typed twice; :gen if the template allows it;
// Enter keeps the current value when there is one.
func promptValue(f Field, current string) (value, kind string, err error) {
	fmt.Fprintf(os.Stderr, "\n  %s\n", f.Name)
	if f.What != "" {
		fmt.Fprintf(os.Stderr, "    What:   %s\n", f.What)
	}
	if f.GetIt != "" {
		fmt.Fprintf(os.Stderr, "    Get it: %s\n", f.GetIt)
	}
	if f.CanGenerate() {
		fmt.Fprintln(os.Stderr, "    Type :gen to have a random value generated for you (32 bytes, base64).")
	}
	if current != "" {
		fmt.Fprintln(os.Stderr, "    Press Enter to keep the current value.")
	}
	for {
		a, err := readHidden(fmt.Sprintf("  %s (hidden): ", f.Name))
		if err != nil {
			return "", "", err
		}
		s := string(a)
		wipe(a)
		switch {
		case s == "" && current != "":
			return current, "kept", nil
		case s == "":
			fmt.Fprintln(os.Stderr, "  This one needs a value. Please enter it.")
			continue
		case s == ":gen" && f.CanGenerate():
			v, err := generate(f.Gen)
			return v, "generated", err
		case s == ":gen":
			fmt.Fprintln(os.Stderr, "  This value can't be generated here. See \"Get it\" above for where it comes from.")
			continue
		case strings.ContainsAny(s, "\r\n"):
			fmt.Fprintln(os.Stderr, "  A value can't contain line breaks. Please try again.")
			continue
		}
		b, err := readHidden(fmt.Sprintf("  %s once more, to confirm (hidden): ", f.Name))
		if err != nil {
			return "", "", err
		}
		same := subtle.ConstantTimeCompare([]byte(s), b) == 1
		wipe(b)
		if same {
			return s, "entered", nil
		}
		fmt.Fprintln(os.Stderr, "  Those two didn't match. Let's try that one again.")
	}
}

func generate(kind string) (string, error) {
	switch kind {
	case genRandom:
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return "", err
		}
		defer wipe(b)
		return base64.StdEncoding.EncodeToString(b), nil
	}
	return "", fmt.Errorf("unknown gen kind %q", kind)
}

// writeItem: port of write_service. ask is the set of fields to prompt for;
// every other field keeps its current value. A field that only the Certs tab
// can make is skipped with a message.
func writeItem(p *PassSession, a *itemAudit, ask map[string]bool) error {
	t := a.t
	ref := t.Ref()
	if a.state == stDuplicate {
		logf("%s: skipped, fix the duplicates first", ref)
		return nil
	}
	asking := false
	for _, f := range t.Fields {
		switch {
		case !ask[f.Name]:
		case f.FromCertsTab():
			logf("%s: %s is skipped. It has to match a certificate, so the Certs tab makes it: run nixlxc and press 5", ref, f.Name)
		default:
			asking = true
		}
	}
	if !asking && len(a.need) > 0 {
		return nil // storing the item again would not complete it
	}
	if asking {
		fmt.Fprintln(os.Stderr)
		logf("%s: please enter the values below", ref)
	}
	newVals := map[string]string{}
	kinds := map[string]string{}
	changed := false
	for _, f := range t.Fields {
		if ask[f.Name] && !f.FromCertsTab() {
			v, k, err := promptValue(f, a.current[f.Name])
			if err != nil {
				return err
			}
			newVals[f.Name], kinds[f.Name] = v, k
		} else {
			newVals[f.Name], kinds[f.Name] = a.current[f.Name], "kept"
		}
		if kinds[f.Name] != "kept" {
			changed = true
		}
	}
	// A re-store with no value changes still repairs field types / stale fields.
	if !changed && a.state == stOK {
		logf("%s: nothing changed", ref)
		return nil
	}
	fmt.Fprintln(os.Stderr)
	for _, f := range t.Fields {
		k := kinds[f.Name]
		if newVals[f.Name] == "" {
			k = "still missing"
		}
		fmt.Fprintf(os.Stderr, "    %-28s %s\n", f.Name, k)
	}
	q := "  Create " + ref + "?"
	if a.oldID != "" {
		q = "  Replace " + ref + "? The new item is created first, then the old one is PERMANENTLY deleted."
	}
	if !confirm(q) {
		logf("%s: cancelled", ref)
		return nil
	}
	return storeItem(p, a, newVals)
}

// errCreateFailed: Proton Pass didn't take the new item. Nothing was changed.
var errCreateFailed = errors.New("Proton Pass did not accept the new item, so nothing was changed. Either this login may not write to the vault, or Proton Pass could not be reached")

// storeItem writes the item a describes with exactly these values: a new item
// first, then the old one (if there is one) is permanently deleted, then
// every field is read back the way a deploy reads it. A template field
// without a value is left out, so an item can be filled in one field at a
// time. Values reach pass-cli only on stdin.
func storeItem(p *PassSession, a *itemAudit, vals map[string]string) error {
	t, oldID := a.t, a.oldID
	ref := t.Ref()
	var fields []newField
	var names []string
	for _, f := range t.Fields {
		if vals[f.Name] != "" {
			fields = append(fields, newField{Kind: "hidden", Title: f.Name, Value: vals[f.Name]})
			names = append(names, f.Name)
		}
	}
	if len(fields) == 0 {
		return fmt.Errorf("%s: there is no value to store, so nothing was changed", ref)
	}
	note := "Managed by nixos-configs: " + t.Rel + ". Edit with nixlxc secrets."
	newID, err := p.createItem(t.Vault, t.Item, note, fields)
	if err != nil {
		if errors.Is(err, errCancelled) {
			return err
		}
		return fmt.Errorf("%s: %w", ref, errCreateFailed)
	}
	if oldID != "" {
		if newID == "" { // not printed: look for it
			list, err := p.listItems(t.Vault)
			if err != nil {
				return err
			}
			ids, err := parseItemIDs(list, t.Item)
			if err != nil {
				return err
			}
			for _, id := range ids {
				if id != oldID {
					newID = id
				}
			}
		}
		if newID == "" || newID == oldID {
			return fmt.Errorf("%s: new item not found after create. Old item %s left untouched", ref, oldID)
		}
		share := a.share
		if share == "" {
			share = p.shareIDFor(t.Vault, oldID)
		}
		if share == "" || p.deleteItem(share, oldID) != nil {
			return fmt.Errorf("%s: new item created, but the old one (ID %s) could not be deleted.\n"+
				"  Two items now share this title and deploys may pick either one.\n"+
				"  Delete the OLDER '%s' in Proton Pass now (ID %s)", ref, oldID, t.Item, oldID)
		}
	}
	// Verify through the same path deploys use.
	got := p.readFields(t.Vault, t.Item, names)
	for _, n := range names {
		if got[n] != vals[n] {
			return fmt.Errorf("%s: %s does not read back as written. Check the item in Proton Pass", ref, n)
		}
	}
	logf("%s: saved and verified", ref)
	return nil
}

// --- targets ----------------------------------------------------------------

const allTarget = "all"

// targetTemplates: the templates for a host, "common" or "all".
func targetTemplates(r *Repo, target string) ([]*Template, error) {
	switch target {
	case allTarget:
		return r.AllTemplates()
	case commonTarget:
		return r.HostTemplates(commonTarget)
	}
	if err := r.ValidateHost(target); err != nil {
		return nil, err
	}
	return r.HostTemplates(target)
}

// cmdSecrets: nixlxc secrets audit|fix|update <target> [service...]; with
// no arguments, the dashboard's Secrets tab.
func (a *App) cmdSecrets(args []string) error {
	const usage = "secrets audit|fix|update <host|common|all> [service...]"
	if len(args) == 0 {
		if !dashboardPossible() {
			return usageErr(usage)
		}
		return a.dashboard(tui.TabSecrets)
	}
	mode, args := args[0], args[1:]
	switch mode {
	case "audit", "fix", "update":
	default:
		return usageErr(usage)
	}
	if len(args) == 0 {
		return usageErr(usage)
	}
	target, services := args[0], args[1:]
	if len(services) > 0 && mode != "update" {
		return usageErr("services can only be named with: secrets update <target> <service...>")
	}
	ts, err := targetTemplates(a.repo, target)
	if err != nil {
		return err
	}
	if len(services) > 0 {
		var picked []*Template
		for _, s := range services {
			found := false
			for _, t := range ts {
				if t.Service == s {
					picked, found = append(picked, t), true
				}
			}
			if !found {
				return fmt.Errorf("no template for '%s' for %s (secrets/%s/ or secrets/common/)", s, target, target)
			}
		}
		ts = picked
	}
	if len(ts) == 0 {
		logf("%s has no stored secrets (Tailscale keys are minted at join time)", target)
		return nil
	}
	role := "viewer"
	if mode != "audit" {
		role = "editor"
	}
	p, _, err := passLogin(role)
	if err != nil {
		return err
	}
	defer p.Close()

	logf("checking the secrets for %s", target)
	audits, err := auditAll(p, ts, func() error { return nil })
	if err != nil {
		return err
	}
	problems := false
	for _, au := range audits {
		if au.state != stOK {
			problems = true
		}
	}
	printAudit(audits)

	switch mode {
	case "audit":
		if problems {
			for _, au := range audits {
				for _, f := range au.t.Fields {
					if f.FromCertsTab() && contains(au.need, f.Name) {
						logf("%s: %s is made on the Certs tab (run nixlxc and press 5), not typed in", au.t.Ref(), f.Name)
					}
				}
			}
			logf("some items need attention (see above). Nothing was changed. To fill in what's missing, run: nixlxc secrets fix %s  (or use update to re-enter values)", target)
			return exitCode(1)
		}
		logf("all items OK. Nothing was changed.")
		return nil
	case "fix":
		return fixAll(p, audits, target)
	case "update":
		for _, au := range audits {
			ask := map[string]bool{}
			for _, f := range au.t.Fields {
				ask[f.Name] = true
			}
			if err := writeItem(p, au, ask); err != nil {
				return err
			}
		}
		logf("done. Push to running containers with: nixlxc rotate <host>")
		return nil
	}
	return nil
}

func fixAll(p *PassSession, audits []*itemAudit, target string) error {
	for _, au := range audits {
		if au.state == stOK {
			continue
		}
		if au.state == stDuplicate {
			logf("%s: skipped, fix the duplicates first", au.t.Ref())
			continue
		}
		if len(au.need) == 0 {
			logf("%s: nothing fix can repair (see above; use update)", au.t.Ref())
			continue
		}
		ask := map[string]bool{}
		for _, f := range au.need {
			ask[f] = true
		}
		if err := writeItem(p, au, ask); err != nil {
			return err
		}
	}
	logf("done. Push to running containers with: nixlxc rotate <host>")
	return nil
}
