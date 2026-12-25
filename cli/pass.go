package main

// Proton Pass: one pass-cli session per run, in the private tmpfs dir, logged
// out and wiped on exit. The token is read at a hidden prompt and given only
// to `pass-cli login`, through that one child's environment.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const passVault = "PassCLI" // the vault the templates reference

type PassSession struct {
	dir       string // pass-cli session dir
	work      string // stripped templates, rendered output
	close     func()
	rendered  map[string][]string // host -> services rendered into work/<host>/
	renderDir string
}

// tokenHelp: how to get a token with that role, printed right before the
// prompt. Commands from the pass-cli docs ("pat create", "pat access grant").
func tokenHelp(role string) string {
	name, expiry, use := "proxmox-deploy", "3m", "only reads secrets (deploy, rotate, audit)"
	if role == "editor" {
		name, expiry, use = "secrets-editor", "1h", "writes vault items (nixlxc secrets fix / update)"
	}
	return fmt.Sprintf(`
  This needs a Proton Pass personal access token with the %s role on the
  '%s' vault. It %s.

  Already have one? Paste it below (it starts with "pst_"). Tokens are shown only
  once at creation, so it's wherever you saved it. Not in the '%s' vault itself.

  No token yet, or it expired? In another terminal, logged in to pass-cli as
  yourself (pass-cli login):

    pass-cli pat create --name %s --expiration %s
    pass-cli pat access grant --personal-access-token-name %s \
      --vault-name %s --role %s

  Expiry options: 1h 1d 1w 1m 3m 6m 1y. To extend an existing token:
  pass-cli pat renew --help (the old token value stops working).

`, strings.ToUpper(role), passVault, use, passVault, name, expiry, name, passVault, role)
}

func (p *PassSession) env() []string {
	return append(scrubbedEnv(),
		"PROTON_PASS_KEY_PROVIDER=fs",
		"PROTON_PASS_SESSION_DIR="+p.dir,
	)
}

// passLogin shows the token help for the role, asks for the token (hidden)
// and starts a session.
func passLogin(role string) (*PassSession, error) {
	if err := requireCmds("pass-cli"); err != nil {
		return nil, err
	}
	if !isTerminal() {
		return nil, errors.New("needs an interactive terminal for the token prompt")
	}
	sessDir, err := privateSubdir("pass-session.")
	if err != nil {
		return nil, err
	}
	work, err := privateSubdir("pass-work.")
	if err != nil {
		os.RemoveAll(sessDir)
		return nil, err
	}
	p := &PassSession{dir: sessDir, work: work, rendered: map[string][]string{}}
	p.close = addCleanup(func() {
		q := cmdOpts{env: p.env(), stdout: io.Discard, stderr: io.Discard, atExit: true}
		if runCmd("pass-cli", []string{"logout"}, q) != nil {
			_ = runCmd("pass-cli", []string{"logout", "--force"}, q)
		}
		os.RemoveAll(sessDir)
		os.RemoveAll(work)
	})

	fmt.Fprint(os.Stderr, tokenHelp(role))
	tok, err := readHidden(fmt.Sprintf("  Proton Pass access token, %s role (hidden): ", role))
	if err != nil {
		p.Close()
		return nil, err
	}
	if len(bytes.TrimSpace(tok)) == 0 {
		p.Close()
		return nil, errors.New("empty token")
	}
	env := append(p.env(), "PROTON_PASS_PERSONAL_ACCESS_TOKEN="+string(bytes.TrimSpace(tok)))
	wipe(tok)
	logf("logging in to Proton Pass")
	err = runCmd("pass-cli", []string{"login"}, cmdOpts{env: env})
	env[len(env)-1] = ""
	if err != nil {
		p.Close()
		return nil, errors.New("pass-cli login failed: wrong, expired or revoked token (see the instructions above)")
	}
	if err := runCmd("pass-cli", []string{"info"}, cmdOpts{env: p.env(), stderr: io.Discard}); err != nil {
		p.Close()
		return nil, errors.New("pass-cli session check (pass-cli info) failed")
	}
	return p, nil
}

// Close logs out and wipes the session and everything rendered.
func (p *PassSession) Close() {
	if p != nil && p.close != nil {
		p.close()
	}
}

func (p *PassSession) cmd(args []string, o cmdOpts) error {
	o.env = p.env()
	return runCmd("pass-cli", args, o)
}

// inject renders template text through pass-cli inject into out (0600).
func (p *PassSession) inject(tmpl []byte, out string, quiet bool) error {
	f, err := os.CreateTemp(p.work, "tmpl.")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(tmpl); err != nil {
		f.Close()
		return err
	}
	f.Close()
	o := cmdOpts{}
	if quiet {
		o.stderr = io.Discard
	}
	return p.cmd([]string{"inject", "--in-file", f.Name(), "--out-file", out, "--force", "--file-mode", "0600"}, o)
}

var reEnvLine = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=.+$`)

// validateRendered checks that every reference resolved to a non-empty
// value. Error messages name variables or line numbers, never values.
func validateRendered(data []byte) error {
	if len(bytes.TrimSpace(data)) == 0 {
		return errors.New("rendered file is empty or missing")
	}
	if bytes.Contains(data, []byte("{{")) || bytes.Contains(data, []byte("pass://")) {
		return errors.New("unresolved reference left in output (check item/field names)")
	}
	for i, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
		if reCommentOrBlank.MatchString(line) {
			continue
		}
		if !reEnvLine.MatchString(line) {
			name, _, ok := strings.Cut(line, "=")
			if !ok || !regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`).MatchString(name) {
				return fmt.Errorf("line %d is malformed (a value containing a line break?)", i+1)
			}
			return fmt.Errorf("%s has an empty value", name)
		}
	}
	return nil
}

// renderHost renders every template the host uses (from comment-free
// copies) into the session's work dir and validates the result.
func (p *PassSession) renderHost(r *Repo, host string) error {
	ts, err := r.HostTemplates(host)
	if err != nil {
		return err
	}
	p.rendered[host] = nil
	if len(ts) == 0 {
		return nil
	}
	dir := filepath.Join(p.work, "render", host)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for _, t := range ts {
		out := filepath.Join(dir, t.Service+".env")
		logf("%s: rendering %s", host, t.Rel)
		if err := p.inject(t.Stripped(), out, false); err != nil {
			return fmt.Errorf("%s: pass-cli inject failed for %s (check `nixlxc secrets audit %s`)", host, t.Service, host)
		}
		data, err := os.ReadFile(out)
		if err != nil {
			return fmt.Errorf("%s: %s: rendered file is missing", host, t.Service)
		}
		verr := validateRendered(data)
		wipe(data)
		if verr != nil {
			return fmt.Errorf("%s: %s: %v", host, t.Service, verr)
		}
		p.rendered[host] = append(p.rendered[host], t.Service)
	}
	return nil
}

func (p *PassSession) renderedFile(host, svc string) string {
	return filepath.Join(p.work, "render", host, svc+".env")
}

// --- vault items --------------------------------------------------------------

// readField returns a field's value via pass-cli inject, exactly how a
// deploy resolves it. Empty = missing or empty.
func (p *PassSession) readField(vault, itemTitle, field string) string {
	out := filepath.Join(p.work, "one.out")
	defer os.Remove(out)
	os.Remove(out)
	tmpl := fmt.Sprintf("V={{ pass://%s/%s/%s }}\n", vault, itemTitle, field)
	if p.inject([]byte(tmpl), out, true) != nil {
		return ""
	}
	data, err := os.ReadFile(out)
	if err != nil || bytes.Contains(data, []byte("{{")) || bytes.Contains(data, []byte("pass://")) {
		wipe(data)
		return ""
	}
	line, _, _ := strings.Cut(string(data), "\n")
	wipe(data)
	return strings.TrimPrefix(line, "V=")
}

func (p *PassSession) jsonOut(args ...string) ([]byte, error) {
	var b bytes.Buffer
	err := p.cmd(args, cmdOpts{stdout: &b, stderr: io.Discard})
	return b.Bytes(), err
}

// itemIDs: IDs of active items with exactly this title. Assumes
// `item list --output json` is {"items":[{"id":..,"title":..}]} as the bash
// version did (the JSON shape isn't documented).
func (p *PassSession) itemIDs(vault, title string) ([]string, error) {
	out, err := p.jsonOut("item", "list", "--vault-name", vault, "--filter-state", "active", "--output", "json")
	if err != nil {
		return nil, fmt.Errorf("pass-cli item list failed for vault '%s' (does it exist, and does the token have access?)", vault)
	}
	return parseItemIDs(out, title)
}

func parseItemIDs(out []byte, title string) ([]string, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(out, &top); err != nil || top["items"] == nil {
		return nil, errors.New("unexpected 'item list' JSON (no .items)")
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(top["items"], &items); err != nil {
		return nil, errors.New("unexpected 'item list' JSON (.items is not a list)")
	}
	var ids []string
	for _, it := range items {
		if jsonString(it["title"]) == title {
			ids = append(ids, jsonScalar(it["id"]))
		}
	}
	return ids, nil
}

// shareIDFor: the share ID `item delete` needs. Which JSON key holds it
// isn't documented, so the likely ones are tried, as the bash version did.
func (p *PassSession) shareIDFor(vault, id string) string {
	if out, err := p.jsonOut("item", "list", "--vault-name", vault, "--output", "json"); err == nil {
		if s := shareIDFromItems(out, id); s != "" {
			return s
		}
	}
	if out, err := p.jsonOut("vault", "list", "--output", "json"); err == nil {
		return shareIDFromVaults(out, vault)
	}
	return ""
}

func shareIDFromItems(out []byte, id string) string {
	var top struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if json.Unmarshal(out, &top) != nil {
		return ""
	}
	for _, it := range top.Items {
		if jsonScalar(it["id"]) == id {
			if s := jsonScalar(it["share_id"]); s != "" {
				return s
			}
			return jsonScalar(it["shareId"])
		}
	}
	return ""
}

// shareIDFromVaults: first object anywhere whose name or title is the vault
// and that has share_id / shareId.
func shareIDFromVaults(out []byte, vault string) string {
	var v any
	if json.Unmarshal(out, &v) != nil {
		return ""
	}
	var found string
	walkJSON(v, func(o map[string]any) bool {
		name, _ := o["name"].(string)
		if name == "" {
			name, _ = o["title"].(string)
		}
		if name != vault {
			return false
		}
		for _, k := range []string{"share_id", "shareId"} {
			if s, ok := o[k].(string); ok && s != "" {
				found = s
				return true
			}
		}
		return false
	})
	return found
}

// walkJSON calls fn on every object (depth first) until fn returns true.
func walkJSON(v any, fn func(map[string]any) bool) bool {
	switch t := v.(type) {
	case map[string]any:
		if fn(t) {
			return true
		}
		for _, c := range t {
			if walkJSON(c, fn) {
				return true
			}
		}
	case []any:
		for _, c := range t {
			if walkJSON(c, fn) {
				return true
			}
		}
	}
	return false
}

type fieldMeta struct{ name, kind string }

// itemFieldMeta: best effort (name, kind) pairs from `item view --output
// json`: any object inside an array that has title/name plus kind/type.
// Empty when the JSON can't be read.
func (p *PassSession) itemFieldMeta(vault, title string) []fieldMeta {
	out, err := p.jsonOut("item", "view", "--vault-name", vault, "--item-title", title, "--output", "json")
	if err != nil {
		return nil
	}
	return parseFieldMeta(out)
}

func parseFieldMeta(out []byte) []fieldMeta {
	var v any
	if json.Unmarshal(out, &v) != nil {
		return nil
	}
	seen := map[fieldMeta]bool{}
	var res []fieldMeta
	var walk func(v any, inArray bool)
	walk = func(v any, inArray bool) {
		switch t := v.(type) {
		case map[string]any:
			if inArray {
				name, ok := t["title"].(string)
				if !ok {
					name, ok = t["name"].(string)
				}
				kindV, hasKind := t["kind"]
				if !hasKind {
					kindV, hasKind = t["type"]
				}
				if ok && hasKind {
					kind, isStr := kindV.(string)
					if !isStr {
						b, _ := json.Marshal(kindV)
						kind = string(b)
					}
					m := fieldMeta{name, strings.ToLower(kind)}
					if !seen[m] {
						seen[m] = true
						res = append(res, m)
					}
				}
			}
			for _, c := range t {
				walk(c, false)
			}
		case []any:
			for _, c := range t {
				walk(c, true)
			}
		}
	}
	walk(v, false)
	return res
}

type newField struct {
	Kind  string `json:"kind"`
	Title string `json:"title"`
	Value string `json:"value"`
}

// createItem creates a note item with hidden custom fields. The JSON goes
// to pass-cli on stdin, never in arguments.
func (p *PassSession) createItem(vault, title, note string, fields []newField) error {
	payload, err := json.Marshal(struct {
		Title       string     `json:"title"`
		Note        string     `json:"note"`
		ExtraFields []newField `json:"extra_fields"`
	}{title, note, fields})
	if err != nil {
		return err
	}
	defer wipe(payload)
	return p.cmd([]string{"item", "create", "note", "--vault-name", vault, "--from-template", "-"},
		cmdOpts{stdin: bytes.NewReader(payload)})
}

func (p *PassSession) deleteItem(shareID, itemID string) error {
	return p.cmd([]string{"item", "delete", "--share-id", shareID, "--item-id", itemID}, cmdOpts{})
}
