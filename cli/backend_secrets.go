package main

// Secrets for the UI: the items the templates read, their audit, and writes.
// No value ever goes into a state type or stays in the backend after a call.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/KleinDev0/NixOS/cli/state"
)

// templateUses: every template any host uses, and which hosts render it.
func templateUses(r *Repo) ([]*Template, map[string][]string, error) {
	ts, err := r.AllTemplates()
	if err != nil {
		return nil, nil, err
	}
	hosts, err := r.Hosts()
	if err != nil {
		return nil, nil, err
	}
	used := map[string][]string{}
	for _, h := range hosts {
		hts, err := r.HostTemplates(h)
		if err != nil {
			return nil, nil, err
		}
		for _, t := range hts {
			used[t.Path] = append(used[t.Path], h)
		}
	}
	return ts, used, nil
}

func baseItemAudit(t *Template, usedBy []string) state.ItemAudit {
	ia := state.ItemAudit{Vault: t.Vault, Item: t.Item, Service: t.Service, Template: t.Rel,
		Common: strings.HasPrefix(t.Rel, "secrets/"+commonTarget+"/"), UsedBy: usedBy}
	for _, f := range t.Fields {
		ia.Fields = append(ia.Fields, state.FieldAudit{Name: f.Name, What: f.What, GetIt: f.GetIt, CanGenerate: f.CanGenerate(), FromCertsTab: f.FromCertsTab()})
	}
	return ia
}

func (b *backend) SecretsInventory() ([]state.ItemAudit, error) {
	ts, used, err := templateUses(b.repo)
	if err != nil {
		return nil, err
	}
	var out []state.ItemAudit
	for _, t := range ts {
		out = append(out, baseItemAudit(t, used[t.Path]))
	}
	return out, nil
}

// auditToState maps an audit to the UI type. a.current holds values and is
// never read here.
func auditToState(a *itemAudit, usedBy []string) state.ItemAudit {
	ia := baseItemAudit(a.t, usedBy)
	switch a.state {
	case stOK:
		ia.State = state.ItemOK
	case stMissing:
		ia.State = state.ItemMissing
		how := "Create it with the values below."
		if !hasTypedField(a.t) {
			how = "The Certs tab makes it, in step 2."
		}
		ia.Issues = append(ia.Issues, fmt.Sprintf("The item %s doesn't exist yet. %s", a.t.Ref(), how))
	case stDuplicate:
		ia.State = state.ItemDuplicate
		ia.DuplicateIDs = append([]string(nil), a.ids...)
		ia.Issues = append(ia.Issues, fmt.Sprintf("%d items share the title %s, so a deploy could read either one. Delete the extras in Proton Pass (their IDs are listed), then check again.", len(a.ids), a.t.Item))
	case stIssues:
		ia.State = state.ItemIssues
	}
	need := map[string]bool{}
	for _, n := range a.need {
		need[n] = true
	}
	for i := range ia.Fields {
		f := &ia.Fields[i]
		switch {
		case a.state == stDuplicate:
			f.State = state.FieldUnknown
		case need[f.Name]:
			f.State = state.FieldMissing
			switch {
			case a.state == stMissing:
			case f.FromCertsTab:
				ia.Issues = append(ia.Issues, fmt.Sprintf("%s has no value. The Certs tab makes it.", f.Name))
			default:
				ia.Issues = append(ia.Issues, fmt.Sprintf("%s has no value. Fill it in.", f.Name))
			}
		case a.notHidden[f.Name] != "":
			f.State = state.FieldNotHidden
			ia.Issues = append(ia.Issues, fmt.Sprintf("%s is a visible %s field in Proton Pass. Store it again to hide it; the value can stay the same.", f.Name, a.notHidden[f.Name]))
		case a.placeholder[f.Name] != "":
			f.State = state.FieldPlaceholder
			ia.Notes = append(ia.Notes, fmt.Sprintf("%s still holds the placeholder %q. That's fine for a first deploy; set the real value later.", f.Name, a.placeholder[f.Name]))
		default:
			f.State = state.FieldOK
		}
	}
	if len(a.stale) > 0 {
		ia.Stale = append([]string(nil), a.stale...)
		ia.Issues = append(ia.Issues, fmt.Sprintf("The item has fields the template doesn't use (%s). Storing the item again drops them.", strings.Join(a.stale, ", ")))
	}
	if a.metaUnknown && a.state != stMissing && a.state != stDuplicate {
		ia.Notes = append(ia.Notes, "Field types and extra fields weren't checked: pass-cli's reply wasn't understood.")
	}
	return ia
}

func (b *backend) AuditSecrets(ctx context.Context) ([]state.ItemAudit, error) {
	ts, used, err := templateUses(b.repo)
	if err != nil {
		return nil, err
	}
	b.passMu.Lock()
	defer b.passMu.Unlock()
	p, err := b.session(state.Viewer)
	if err != nil {
		return nil, err
	}
	var out []state.ItemAudit
	err = withReadCtx(ctx, func() error {
		as, err := auditAll(p, ts, func() error {
			if ctx.Err() != nil {
				return state.ErrCancelled
			}
			return nil
		})
		for _, a := range as {
			out = append(out, auditToState(a, used[a.t.Path]))
			a.current = nil
		}
		return err
	})
	if err = b.sessionEnded(p, err); err != nil {
		return nil, err
	}
	return out, nil
}

// withReadCtx runs pass-cli reads. They take no context of their own and
// write nothing to the terminal (their stderr is discarded), so ctx is
// checked between them. It must not take the operation slot: a running plan
// holds that and may be waiting for passMu, which the caller holds.
func withReadCtx(ctx context.Context, fn func() error) error {
	if ctx.Err() != nil {
		return state.ErrCancelled
	}
	return fn()
}

// findTemplate: the template that reads vault/item.
func findTemplate(r *Repo, vault, item string) (*Template, error) {
	ts, err := r.AllTemplates()
	if err != nil {
		return nil, err
	}
	for _, t := range ts {
		if t.Vault == vault && t.Item == item {
			return t, nil
		}
	}
	return nil, fmt.Errorf("no secret template reads %s/%s", printable(vault), printable(item))
}

// hasTypedField: the template has a value for the user to fill in.
func hasTypedField(t *Template) bool {
	for _, f := range t.Fields {
		if !f.FromCertsTab() {
			return true
		}
	}
	return false
}

// checkSecretWrite: what is wrong with w before anything is read, or nil.
func checkSecretWrite(t *Template, w state.SecretWrite) error {
	known := map[string]Field{}
	for _, f := range t.Fields {
		known[f.Name] = f
	}
	for n, in := range w.Fields {
		f, ok := known[n]
		switch {
		case !ok:
			return fmt.Errorf("%s has no field called %s. The template %s lists the fields it uses", t.Ref(), printable(n), t.Rel)
		case f.FromCertsTab():
			return fmt.Errorf("%s has to match a certificate, so it can't be typed in or generated here. The Certs tab makes both", n)
		case in.Generate && !f.CanGenerate():
			return fmt.Errorf("%s can't be generated: it has to be a value from elsewhere. %s", n, f.GetIt)
		case !in.Generate && in.Value == "":
			return fmt.Errorf("%s is empty. Type a value", n)
		case !in.Generate && strings.ContainsAny(in.Value, "\r\n"):
			return fmt.Errorf("the value for %s contains a line break, which a secret can't hold. Type it on one line", n)
		}
	}
	return nil
}

// SaveSecret stores the given fields of one item now. Fields not given keep
// their value, read right before writing; ones that have none yet stay
// missing. It returns the item's new state.
func (b *backend) SaveSecret(ctx context.Context, w state.SecretWrite) (state.ItemAudit, error) {
	return b.saveSecret(ctx, false, w)
}

// errExtraFields: storing the item would delete fields.
var errExtraFields = errors.New("saving would delete fields")

// extraFieldsError names what storing the item would delete, or is nil. An
// item whose fields can't be listed counts as one that has some.
func extraFieldsError(t *Template, stale []string, unknown bool) error {
	switch {
	case unknown:
		return fmt.Errorf("%w: it could not be read which ones %s has, so nothing was changed. Change the value in the Proton Pass app instead", errExtraFields, t.Ref())
	case len(stale) > 0:
		return fmt.Errorf("%w: %s also has %s, which the templates in this checkout don't know. Another branch may need them. Use a checkout that knows them, or change the value in the Proton Pass app", errExtraFields, t.Ref(), strings.Join(stale, ", "))
	}
	return nil
}

// checkExtraFields is extraFieldsError for the item as it is now. It needs a
// session and only reads.
func (b *backend) checkExtraFields(t *Template) error {
	b.passMu.Lock()
	defer b.passMu.Unlock()
	p, err := b.session(state.Viewer)
	if err != nil {
		return err
	}
	a, err := auditItem(p, t)
	if err != nil {
		return b.sessionEnded(p, err)
	}
	return extraFieldsError(t, a.stale, a.metaUnknown)
}

// saveSecret is SaveSecret. keepExtra: refuse when the item has fields that
// the template doesn't, which storing it would delete.
func (b *backend) saveSecret(ctx context.Context, keepExtra bool, w state.SecretWrite) (state.ItemAudit, error) {
	var res state.ItemAudit
	t, err := findTemplate(b.repo, w.Vault, w.Item)
	if err != nil {
		return res, err
	}
	if err := checkSecretWrite(t, w); err != nil {
		return res, err
	}
	_, used, err := templateUses(b.repo)
	if err != nil {
		return res, err
	}
	err = withOp(ctx, nil, nil, func() error {
		b.passMu.Lock()
		defer b.passMu.Unlock()
		sess, err := b.session(state.Editor)
		if err != nil {
			return err
		}
		cur, err := auditItem(sess, t)
		if err := b.sessionEnded(sess, err); err != nil {
			return err
		}
		if cur.state == stDuplicate {
			return fmt.Errorf("%d items share the title %s, so nothing was changed. Delete the extras in Proton Pass first (IDs: %s)", len(cur.ids), t.Item, strings.Join(cur.ids, ", "))
		}
		if keepExtra {
			if err := extraFieldsError(t, cur.stale, cur.metaUnknown); err != nil {
				return err
			}
		}
		vals := map[string]string{}
		for _, f := range t.Fields {
			in, given := w.Fields[f.Name]
			switch {
			case given && in.Generate:
				if vals[f.Name], err = generate(f.Gen); err != nil {
					return err
				}
			case given:
				vals[f.Name] = in.Value
			case cur.current[f.Name] != "":
				vals[f.Name] = cur.current[f.Name]
			}
		}
		if err := storeItem(sess, cur, vals); err != nil {
			if errors.Is(err, errCreateFailed) {
				b.distrustToken(sess)
			}
			return b.sessionEnded(sess, err)
		}
		res = auditToState(auditStored(t, vals), used[t.Path])
		return nil
	})
	return res, err
}

// auditStored: the audit of an item storeItem just wrote and read back.
func auditStored(t *Template, vals map[string]string) *itemAudit {
	a := &itemAudit{t: t, state: stOK, placeholder: map[string]string{}}
	for _, f := range t.Fields {
		v := vals[f.Name]
		if v == "" {
			a.need = append(a.need, f.Name)
			a.state = stIssues
		}
		for _, ph := range placeholders {
			if v == ph {
				a.placeholder[f.Name] = ph
			}
		}
	}
	return a
}
