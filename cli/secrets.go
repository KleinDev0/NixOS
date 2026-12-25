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
	"fmt"
	"os"
	"strings"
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
	need    []string          // fields missing or empty (field names)
	current map[string]string // field name -> current value
	field   map[string]string // field name -> OK / missing / empty / placeholder
	issues  []string
	notes   []string
}

// auditItem: port of audit_service.
func auditItem(p *PassSession, t *Template) (*itemAudit, error) {
	a := &itemAudit{t: t, state: stOK, current: map[string]string{}, field: map[string]string{}}
	ids, err := p.itemIDs(t.Vault, t.Item)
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
	for _, f := range t.Fields {
		v := p.readField(t.Vault, t.Item, f.Name)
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
				a.notes = append(a.notes, fmt.Sprintf("%s: placeholder '%s' (fine for a first deploy; set the real value later)", f.Name, ph))
			}
		}
	}
	meta := p.itemFieldMeta(t.Vault, t.Item)
	if len(meta) == 0 {
		a.notes = append(a.notes, "field types / stale fields: not checked (item view JSON not understood)")
	} else {
		inTmpl := map[string]bool{}
		for _, f := range t.Fields {
			inTmpl[f.Name] = true
			for _, m := range meta {
				if m.name == f.Name {
					if m.kind != "" && m.kind != "hidden" {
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
	if f.Gen != "" {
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
		case s == ":gen" && f.Gen != "":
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
	case "base64-32":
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
// every other field keeps its current value.
func writeItem(p *PassSession, a *itemAudit, ask map[string]bool) error {
	t := a.t
	ref := t.Ref()
	if a.state == stDuplicate {
		logf("%s: skipped, fix the duplicates first", ref)
		return nil
	}
	fmt.Fprintln(os.Stderr)
	logf("%s: please enter the values below", ref)
	newVals := map[string]string{}
	kinds := map[string]string{}
	changed := false
	for _, f := range t.Fields {
		if ask[f.Name] {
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
		fmt.Fprintf(os.Stderr, "    %-28s %s\n", f.Name, kinds[f.Name])
	}
	q := "  Create " + ref + "?"
	if a.oldID != "" {
		q = "  Replace " + ref + "? The new item is created first, then the old one is PERMANENTLY deleted."
	}
	if !confirm(q) {
		logf("%s: cancelled", ref)
		return nil
	}
	var fields []newField
	for _, f := range t.Fields {
		fields = append(fields, newField{Kind: "hidden", Title: f.Name, Value: newVals[f.Name]})
	}
	note := "Managed by nixos-configs: " + t.Rel + ". Edit with nixlxc secrets."
	if err := p.createItem(t.Vault, t.Item, note, fields); err != nil {
		return fmt.Errorf("%s: create failed (does the token have the editor role on '%s'?). Nothing was changed", ref, t.Vault)
	}
	if a.oldID != "" {
		ids, err := p.itemIDs(t.Vault, t.Item)
		if err != nil {
			return err
		}
		newID := ""
		for _, id := range ids {
			if id != a.oldID {
				newID = id
			}
		}
		if newID == "" {
			return fmt.Errorf("%s: new item not found after create. Old item %s left untouched", ref, a.oldID)
		}
		share := p.shareIDFor(t.Vault, a.oldID)
		if share == "" || p.deleteItem(share, a.oldID) != nil {
			return fmt.Errorf("%s: new item created, but the old one (ID %s) could not be deleted.\n"+
				"  Two items now share this title and deploys may pick either one.\n"+
				"  Delete the OLDER '%s' in Proton Pass now (ID %s)", ref, a.oldID, t.Item, a.oldID)
		}
	}
	// Verify field by field through the same path deploys use.
	for _, f := range t.Fields {
		if p.readField(t.Vault, t.Item, f.Name) != newVals[f.Name] {
			return fmt.Errorf("%s: %s does not read back as written. Check the item in Proton Pass", ref, f.Name)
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

// chooseTarget: guided list of every host, common and everything.
func chooseTarget(r *Repo, title string) (string, error) {
	hosts, err := r.Hosts()
	if err != nil {
		return "", err
	}
	var items []item
	var keys []string
	items = append(items, item{label: "common", detail: "Shared by every host (your admin SSH key)"})
	keys = append(keys, commonTarget)
	for _, h := range hosts {
		ts, err := r.HostTemplates(h)
		if err != nil {
			return "", err
		}
		var svcs []string
		for _, t := range ts {
			if !strings.HasPrefix(t.Rel, "secrets/"+commonTarget+"/") {
				svcs = append(svcs, t.Service)
			}
		}
		d := "Only the shared secrets, none of its own"
		if len(svcs) > 0 {
			d = "Its own (" + strings.Join(svcs, ", ") + ") plus the shared ones"
		}
		items = append(items, item{label: h, detail: d})
		keys = append(keys, h)
	}
	items = append(items, item{label: "everything", detail: "Every secret that any host uses"})
	keys = append(keys, allTarget)
	i, err := pickOne(title, items, "go back")
	if err != nil || i < 0 {
		return "", err
	}
	return keys[i], nil
}

// cmdSecrets: nixlxc secrets [audit|fix|update] [target] [service...]
func (a *App) cmdSecrets(args []string) error {
	mode, target := "", ""
	var services []string
	if len(args) > 0 {
		mode, args = args[0], args[1:]
	}
	switch mode {
	case "", "audit", "fix", "update":
	default:
		return usageErr("secrets audit|fix|update [host|common|all] [service...]")
	}
	if len(args) > 0 {
		target, services = args[0], args[1:]
	}
	if len(services) > 0 && mode != "update" {
		return usageErr("services can only be named with: secrets update <target> <service...>")
	}
	guided := false
	if target == "" {
		if !isTerminal() {
			return usageErr("secrets audit|fix|update <host|common|all>")
		}
		guided = true
		t, err := chooseTarget(a.repo, "Which secrets would you like to work on?")
		if err != nil || t == "" {
			return err
		}
		target = t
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
	if mode == "" {
		i, err := pickOne("What would you like to do with them?", []item{
			{label: "Check only", detail: "Changes nothing. Needs a token with the viewer role"},
			{label: "Check and fix", detail: "Then fill in or change values. Needs a token with the editor role"},
		}, "go back")
		if err != nil || i < 0 {
			return err
		}
		mode = map[int]string{0: "audit", 1: "edit"}[i]
	}

	role := "viewer"
	if mode != "audit" {
		role = "editor"
	}
	p, err := passLogin(role)
	if err != nil {
		return err
	}
	defer p.Close()

	logf("checking the secrets for %s", target)
	var audits []*itemAudit
	problems := false
	for _, t := range ts {
		au, err := auditItem(p, t)
		if err != nil {
			return err
		}
		audits = append(audits, au)
		if au.state != stOK {
			problems = true
		}
	}
	printAudit(audits)

	switch mode {
	case "audit":
		if problems {
			logf("some items need attention (see above). Nothing was changed. To fill in what's missing, run: nixlxc secrets fix %s  (or use update to re-enter values)", target)
			if guided {
				return nil
			}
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
	// guided edit
	for {
		i, err := pickOne("What would you like to do next?", []item{
			{label: "Fill in what's missing", detail: "You're only asked for fields that are missing or empty", disabled: !problems},
			{label: "Change fields you choose", detail: "Pick them from a list. Any others keep their value"},
		}, "go back")
		if err != nil || i < 0 {
			return err
		}
		if i == 0 {
			return fixAll(p, audits, target)
		}
		return updateChosen(p, audits, target)
	}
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

// updateChosen: the user picks fields from a list; only those are asked.
func updateChosen(p *PassSession, audits []*itemAudit, target string) error {
	type ref struct {
		a *itemAudit
		f string
	}
	var items []item
	var refs []ref
	for _, au := range audits {
		for _, f := range au.t.Fields {
			d := au.field[f.Name]
			if f.What != "" {
				d += "  " + f.What
			}
			items = append(items, item{label: au.t.Item + " / " + f.Name, detail: d, disabled: au.state == stDuplicate})
			refs = append(refs, ref{au, f.Name})
		}
	}
	sel, err := pickMany("Which fields would you like to change?", items)
	if err != nil || len(sel) == 0 {
		return err
	}
	byAudit := map[*itemAudit]map[string]bool{}
	var order []*itemAudit
	for _, i := range sel {
		r := refs[i]
		if byAudit[r.a] == nil {
			byAudit[r.a] = map[string]bool{}
			order = append(order, r.a)
		}
		byAudit[r.a][r.f] = true
	}
	for _, au := range order {
		// Fields without a current value (or a missing item) must be entered
		// too, or the new item would get empty values.
		for _, f := range au.need {
			byAudit[au][f] = true
		}
		if err := writeItem(p, au, byAudit[au]); err != nil {
			return err
		}
	}
	logf("done. Push to running containers with: nixlxc rotate <host>")
	return nil
}
