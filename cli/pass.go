package main

// Proton Pass: a pass-cli session lives in the private tmpfs dir and is
// logged out and wiped on Close and on every exit path. It starts with
// pass-cli's own browser login, run on the user's terminal (nixlxc never sees
// the password or the extra password), or with an access token, which is
// given only to `pass-cli login`, through that one child's environment.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const passVault = "PassCLI" // the vault the templates reference

type PassSession struct {
	dir   string // pass-cli session dir
	work  string // stripped templates, one-off reads
	close func()

	// Closing cancels ctx, which stops the session's pass-cli commands, and
	// waits for them: one that went on could store a login in a directory
	// that is already gone.
	ctx      context.Context
	busy     sync.RWMutex // read-locked while a pass-cli command runs
	loggedIn atomic.Bool
}

// logoutLimit bounds a logout, so quitting never hangs.
var logoutLimit = 10 * time.Second

// logoutFailed: a login was removed here, but maybe not at Proton.
var logoutFailed atomic.Bool

// The menu is from proton.me/support/log-out-all-other-sessions.
const logoutFailedNote = `nixlxc removed its Proton Pass login from this computer, but logging out at Proton
did not succeed, so Proton may still list the session. To end it, log in at
account.proton.me, open Settings > All settings > Security and privacy >
Session management, and revoke it there.`

// hasLogin: a pass-cli session directory holds a login. The file is never read.
func hasLogin(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, "session.json"))
	return err == nil
}

// passCLILogin: pass-cli itself is logged in on this computer, in its own
// session directory, which nixlxc never uses.
func passCLILogin() bool {
	dir := os.Getenv("PROTON_PASS_SESSION_DIR")
	if dir == "" {
		data := os.Getenv("XDG_DATA_HOME")
		if !filepath.IsAbs(data) {
			home, err := os.UserHomeDir()
			if err != nil {
				return false
			}
			data = filepath.Join(home, ".local", "share")
		}
		dir = filepath.Join(data, "proton-pass-cli", ".session")
	}
	return hasLogin(dir)
}

// endPassSession logs out the session in dir and removes it, also when the
// logout fails. pass-cli's own 'logout --force' would only do the latter.
func endPassSession(dir string, loggedIn bool) {
	loggedIn = loggedIn || hasLogin(dir)
	ctx, cancel := context.WithTimeout(context.Background(), logoutLimit)
	defer cancel()
	err := runCmd("pass-cli", []string{"logout"}, cmdOpts{ctx: ctx, env: passEnv(dir), stdout: io.Discard, stderr: io.Discard, atExit: true})
	if err != nil && loggedIn {
		logoutFailed.Store(true)
	}
	os.RemoveAll(dir)
}

// webLoginHelp: what logging in with the browser does.
const webLoginHelp = `Open the link pass-cli prints and log in to Proton. If it asks for your extra
password, type it in this terminal.

This login can read and change everything in your Proton Pass account, not only
the '` + passVault + `' vault. nixlxc uses it only for the items its templates name.

You stay logged in until this command is done. nixlxc then logs out.`

// passCLILoginNote: shown before a login when passCLILogin.
const passCLILoginNote = `pass-cli itself is also logged in on this computer, but nixlxc doesn't use that
login, and 'pass-cli logout' ends it.`

// tokenHelp: how to get a token with that role, shown right before the
// token is asked for. Commands from the pass-cli docs ("pat create", "pat
// access grant").
func tokenHelp(role string) string {
	name, expiry, use := "proxmox-deploy", "3m", "only reads secrets (deploy, rotate, audit)"
	if role == "editor" {
		name, expiry, use = "secrets-editor", "1h", "writes vault items (filling in or changing secrets)"
	}
	return fmt.Sprintf(`
  An access token reaches only the '%s' vault. This needs one with the
  %s role. It %s.

  Already have one? Paste it below (it starts with "pst_"). Tokens are shown only
  once, when they are created.

  No token yet, or it expired? In another terminal, log in to pass-cli
  as yourself, create the token, and log out again:

    pass-cli login
    pass-cli pat create --name %s --expiration %s
    pass-cli pat access grant --personal-access-token-name %s \
      --vault-name %s --role %s
    pass-cli logout

  Without that logout, pass-cli stays logged in on this computer.

  Expiry options: 1h 1d 1w 1m 3m 6m 1y. To extend an existing token:
  pass-cli pat renew --help (the old token value stops working).

`, passVault, strings.ToUpper(role), use, name, expiry, name, passVault, role)
}

// passEnv: the environment for pass-cli with its session in dir.
func passEnv(dir string) []string {
	return append(scrubbedEnv(),
		"PROTON_PASS_KEY_PROVIDER=fs",
		"PROTON_PASS_SESSION_DIR="+dir,
	)
}

// passLogin (line mode) starts a session with at least the role: Enter logs
// in with the browser, which can read and write; a pasted token is used as it
// is. web says which it was.
func passLogin(role string) (p *PassSession, web bool, err error) {
	if err := requireCmds("pass-cli"); err != nil {
		return nil, false, err
	}
	if !isTerminal() {
		return nil, false, errors.New("needs an interactive terminal for the Proton Pass login")
	}
	help := webLoginHelp
	if passCLILogin() {
		help += "\n\n" + passCLILoginNote
	}
	fmt.Fprintf(os.Stderr, "\n  Proton Pass login. Press Enter to log in with your browser.\n\n%s\n%s", indent(help, "  "), tokenHelp(role))
	tok, err := readHidden(fmt.Sprintf("  Press Enter for the browser login, or paste an access token, %s role (hidden): ", role))
	if err != nil {
		return nil, false, err
	}
	defer wipe(tok)
	if len(bytes.TrimSpace(tok)) == 0 {
		p, err := passLoginWeb(func(c *exec.Cmd) error { return lineFrontend{}.RunInTerminal(c, "") })
		return p, true, err
	}
	p, err = passLoginToken(nil, role, tok)
	return p, false, err
}

// newPassSession: the private directories of a session that is not logged in
// yet.
func newPassSession() (*PassSession, error) {
	sessDir, err := privateSubdir(sessionPrefix)
	if err != nil {
		return nil, err
	}
	work, err := privateSubdir("pass-work.")
	if err != nil {
		os.RemoveAll(sessDir)
		return nil, err
	}
	ctx, stop := context.WithCancel(context.Background())
	p := &PassSession{dir: sessDir, work: work, ctx: ctx}
	p.close = addCleanup(func() {
		stop()
		p.busy.Lock()
		defer p.busy.Unlock()
		endPassSession(sessDir, p.loggedIn.Load())
		os.RemoveAll(work)
	})
	return p, nil
}

// passLoginWeb starts a session with pass-cli's browser login. run gives the
// command the real terminal: pass-cli prints the link there and asks for the
// extra password itself. Ctrl-C then stops the login, not nixlxc.
func passLoginWeb(run func(*exec.Cmd) error) (*PassSession, error) {
	if err := requireCmds("pass-cli"); err != nil {
		return nil, err
	}
	p, err := newPassSession()
	if err != nil {
		return nil, err
	}
	c := exec.CommandContext(p.ctx, "pass-cli", "login")
	c.Env = passEnv(p.dir)
	p.busy.RLock()
	ended := sync.OnceFunc(p.busy.RUnlock)
	c.Cancel = func() error {
		defer ended()
		err := c.Process.Kill()
		waitExit(c.Process.Pid)
		return err
	}
	terminalLent.Store(true)
	err = run(c)
	terminalLent.Store(false)
	if errors.Is(err, errCancelled) {
		// The UI stopped and may have left pass-cli running. Closing the
		// session then ends it, which Cancel reports; if it never started,
		// nothing does.
		time.AfterFunc(2*time.Second, ended)
	} else {
		ended()
	}
	if err != nil {
		stopped := p.ctx.Err() != nil
		p.Close()
		if stopped || errors.Is(err, errCancelled) || interrupted(err) {
			return nil, errCancelled
		}
		return nil, fmt.Errorf("pass-cli login did not finish (%v)", err)
	}
	p.loggedIn.Store(true)
	return p, p.check(nil)
}

// waitExit waits until the child has ended, and leaves its exit status to
// whoever waits for it.
func waitExit(pid int) {
	const pPID, wEXITED, wNOWAIT = 1, 0x4, 0x1000000
	for {
		_, _, e := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(pid), 0, wEXITED|wNOWAIT, 0, 0)
		if e != syscall.EINTR {
			return
		}
	}
}

// interrupted: the child was stopped with Ctrl-C.
func interrupted(err error) bool {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return false
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	return ee.ExitCode() == 130 || ok && ws.Signaled() && ws.Signal() == syscall.SIGINT
}

// check: the new session works. It is closed when it doesn't.
func (p *PassSession) check(ctx context.Context) error {
	if err := p.cmd([]string{"info"}, cmdOpts{ctx: ctx, stdout: io.Discard, stderr: io.Discard}); err != nil {
		p.Close()
		return errors.New("pass-cli session check (pass-cli info) failed")
	}
	return nil
}

// passLoginToken starts a session with the token. The token only goes into
// the environment of `pass-cli login`.
func passLoginToken(ctx context.Context, role string, tok []byte) (*PassSession, error) {
	if err := requireCmds("pass-cli"); err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(tok)) == 0 {
		return nil, errors.New("empty token")
	}
	p, err := newPassSession()
	if err != nil {
		return nil, err
	}
	env := append(passEnv(p.dir), "PROTON_PASS_PERSONAL_ACCESS_TOKEN="+string(bytes.TrimSpace(tok)))
	logf("logging in to Proton Pass")
	err = p.cmd([]string{"login"}, cmdOpts{ctx: ctx, env: env, stdout: io.Discard, stderr: io.Discard})
	env[len(env)-1] = ""
	if err != nil {
		p.Close()
		if errors.Is(err, errCancelled) {
			return nil, err
		}
		return nil, errors.New("pass-cli login failed: wrong, expired or revoked token (see the instructions above)")
	}
	p.loggedIn.Store(true)
	return p, p.check(ctx)
}

// Close logs out and wipes the session.
func (p *PassSession) Close() {
	if p != nil && p.close != nil {
		p.close()
	}
}

// cmd runs a pass-cli command in the session, until it ends or the session is
// closed.
func (p *PassSession) cmd(args []string, o cmdOpts) error {
	if o.env == nil {
		o.env = passEnv(p.dir)
	}
	if o.ctx == nil {
		o.ctx = opCtx()
	}
	if o.ctx == nil {
		o.ctx = context.Background()
	}
	// Not runCmd's own way to stop at the exit: that never returns, and
	// closing the session waits for this.
	o.atExit = true
	err := func() error {
		p.busy.RLock()
		defer p.busy.RUnlock()
		ctx, cancel := context.WithCancel(o.ctx)
		defer cancel()
		defer context.AfterFunc(p.ctx, cancel)()
		if p.ctx.Err() != nil {
			return errCancelled
		}
		o.ctx = ctx
		return runCmd("pass-cli", args, o)
	}()
	if p.ctx.Err() != nil && isExiting() {
		select {} // the process is about to end; don't report this as a failure
	}
	return err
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

// renderSet: rendered env files for some hosts, in their own private dir so
// they outlive a logout until the operation using them is done.
type renderSet struct {
	dir   string
	svcs  map[string][]string // host -> services rendered
	close func()
}

func newRenderSet() (*renderSet, error) {
	d, err := privateSubdir("render.")
	if err != nil {
		return nil, err
	}
	rs := &renderSet{dir: d, svcs: map[string][]string{}}
	rs.close = addCleanup(func() { os.RemoveAll(d) })
	return rs, nil
}

// Close removes the rendered files.
func (rs *renderSet) Close() {
	if rs != nil && rs.close != nil {
		rs.close()
	}
}

func (rs *renderSet) file(host, svc string) string {
	return filepath.Join(rs.dir, host, svc+".env")
}

// renderHost renders every template the host uses (from comment-free
// copies) into rs and validates the result.
func (p *PassSession) renderHost(r *Repo, rs *renderSet, host string) error {
	ts, err := r.HostTemplates(host)
	if err != nil {
		return err
	}
	rs.svcs[host] = nil
	if len(ts) == 0 {
		return nil
	}
	dir := filepath.Join(rs.dir, host)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for _, t := range ts {
		out := rs.file(host, t.Service)
		logf("%s: rendering %s", host, t.Rel)
		if err := p.inject(t.Stripped(), out, false); err != nil {
			if errors.Is(err, errCancelled) {
				return err
			}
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
		rs.svcs[host] = append(rs.svcs[host], t.Service)
	}
	return nil
}

// --- vault items --------------------------------------------------------------

// readField returns a field's value via pass-cli inject, exactly how a
// deploy resolves it. Empty = missing or empty.
func (p *PassSession) readField(vault, itemTitle, field string) string {
	vals, _ := p.injectFields(vault, itemTitle, []string{field})
	return vals[field]
}

// readFields: the fields' values, read in one call (each pass-cli call takes
// seconds). inject fails as a whole when one field is missing, and a value
// with a line break makes the output ambiguous; then each is read on its own.
func (p *PassSession) readFields(vault, itemTitle string, fields []string) map[string]string {
	if len(fields) == 0 {
		return map[string]string{}
	}
	if vals, ok := p.injectFields(vault, itemTitle, fields); ok {
		return vals
	}
	vals := map[string]string{}
	for _, f := range fields {
		vals[f] = p.readField(vault, itemTitle, f)
	}
	return vals
}

// injectFields renders one line per field. ok is false when the output isn't
// exactly that; a single field then still gets its first line.
func (p *PassSession) injectFields(vault, itemTitle string, fields []string) (vals map[string]string, ok bool) {
	out := filepath.Join(p.work, "read.out")
	defer os.Remove(out)
	os.Remove(out)
	var tmpl strings.Builder
	for i, f := range fields {
		fmt.Fprintf(&tmpl, "V%d={{ pass://%s/%s/%s }}\n", i, vault, itemTitle, f)
	}
	if p.inject([]byte(tmpl.String()), out, true) != nil {
		return nil, false
	}
	data, err := os.ReadFile(out)
	defer wipe(data)
	if err != nil || bytes.Contains(data, []byte("{{")) || bytes.Contains(data, []byte("pass://")) {
		return nil, false
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != len(fields) && len(fields) != 1 {
		return nil, false
	}
	vals = map[string]string{}
	for i, f := range fields {
		v, found := strings.CutPrefix(lines[i], fmt.Sprintf("V%d=", i))
		if !found {
			return nil, false
		}
		vals[f] = v
	}
	return vals, true
}

func (p *PassSession) jsonOut(args ...string) ([]byte, error) {
	var b bytes.Buffer
	err := p.cmd(args, cmdOpts{stdout: &b, stderr: io.Discard})
	return b.Bytes(), err
}

// listItems: `item list --output json` of a vault's active items:
// {"items":[{"id":..,"title":..,"share_id":..}]}.
func (p *PassSession) listItems(vault string) ([]byte, error) {
	out, err := p.jsonOut("item", "list", "--vault-name", vault, "--filter-state", "active", "--output", "json")
	if err != nil {
		return nil, fmt.Errorf("pass-cli item list failed for vault '%s' (does it exist, and does this login have access to it?)", vault)
	}
	return out, nil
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
// json`: any object inside an array that has title/name plus either
// content:{"Hidden":value} (what pass-cli 2.7 prints; the key is the kind)
// or kind/type. Empty when the JSON can't be read.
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
				if c, isMap := t["content"].(map[string]any); !hasKind && isMap && len(c) == 1 {
					for k := range c {
						kindV, hasKind = k, true
					}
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

// createItem creates a note item with hidden custom fields and returns the
// new item's ID, which pass-cli prints ("" if it printed anything else). The
// JSON goes to pass-cli on stdin, never in arguments.
func (p *PassSession) createItem(vault, title, note string, fields []newField) (string, error) {
	payload, err := json.Marshal(struct {
		Title       string     `json:"title"`
		Note        string     `json:"note"`
		ExtraFields []newField `json:"extra_fields"`
	}{title, note, fields})
	if err != nil {
		return "", err
	}
	defer wipe(payload)
	var out bytes.Buffer
	err = p.cmd([]string{"item", "create", "note", "--vault-name", vault, "--from-template", "-"},
		cmdOpts{stdin: bytes.NewReader(payload), stdout: &out})
	id := strings.TrimSpace(out.String())
	if !reItemID.MatchString(id) {
		id = ""
	}
	return id, err
}

var reItemID = regexp.MustCompile(`^[A-Za-z0-9_=-]+$`)

func (p *PassSession) deleteItem(shareID, itemID string) error {
	return p.cmd([]string{"item", "delete", "--share-id", shareID, "--item-id", itemID}, cmdOpts{})
}
