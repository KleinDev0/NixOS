package main

// state.Backend on top of the repo, the settings file, the cluster (root
// SSH) and Proton Pass. Reads never change anything; every change is a
// state.Plan whose Run does the work, reporting through state.Progress.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KleinDev0/NixOS/cli/state"
)

type backend struct {
	repo *Repo
	// interactive: line mode on a terminal, where ssh may ask itself.
	interactive bool

	mu     sync.Mutex // guards the fields below
	fe     state.Frontend
	cl     *Cluster
	clKey  string // the PVE_HOST cl was made for
	api    *pveAPI
	apiKey string // the settings api was made for
	pass   *PassSession
	role   state.Role
	// passToken: the session came from a token, whose role is only what the
	// user said it is.
	passToken bool

	// passMu serialises pass-cli use (one session, one work dir).
	passMu sync.Mutex
}

var (
	_ state.Backend    = (*backend)(nil)
	_ state.APIBackend = (*backend)(nil)
)

// newBackend: the backend for a full-screen UI. Call Attach with the UI's
// Frontend before anything else; from then on nothing writes to the terminal.
func newBackend(repo *Repo) state.Backend {
	return &backend{repo: repo}
}

// newLineBackend: the backend line-mode subcommands use. On a terminal, ssh
// asks for passwords itself, as it always did.
func newLineBackend(repo *Repo) *backend {
	return &backend{repo: repo, interactive: isTerminal(), fe: lineFrontend{}}
}

// Attach sets who drives the backend. Any Frontend other than line mode's
// owns the terminal: from then on nothing is written to it directly and
// child processes get no controlling terminal.
func (b *backend) Attach(fe state.Frontend) {
	b.mu.Lock()
	b.fe = fe
	b.mu.Unlock()
	_, line := fe.(lineFrontend)
	setUIOwnsTerminal(!line)
}

func (b *backend) frontend() state.Frontend {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fe
}

// runner wraps an operation as a Plan.Run: one at a time, reporting to p,
// asking through the Frontend.
func (b *backend) runner(fn func(ctx context.Context) error) func(context.Context, state.Progress) error {
	return func(ctx context.Context, p state.Progress) error {
		ask := func(ctx context.Context, q state.Prompt) (string, error) {
			fe := b.frontend()
			if fe == nil {
				return "", errors.New("nothing is attached that could ask a question")
			}
			return fe.Ask(ctx, q)
		}
		return withOp(ctx, p, ask, func() error { return fn(ctx) })
	}
}

// --- repo ---------------------------------------------------------------------

func (b *backend) Inventory() (state.Inventory, error) {
	inv := state.Inventory{RepoRoot: b.repo.Root}
	hosts, err := b.repo.Hosts()
	if err != nil {
		return inv, err
	}
	apps := map[string]bool{}
	for _, h := range hosts {
		spec, err := b.hostSpec(h)
		if err != nil {
			return inv, err
		}
		for _, u := range spec.NAS {
			apps[u.App] = true
		}
		inv.Hosts = append(inv.Hosts, spec)
	}
	for a := range apps {
		inv.NASApps = append(inv.NASApps, a)
	}
	sort.Strings(inv.NASApps)
	return inv, nil
}

func (b *backend) hostSpec(h string) (state.HostSpec, error) {
	c, err := b.repo.LoadConf(h)
	if err != nil {
		return state.HostSpec{}, err
	}
	spec := state.HostSpec{Name: h, Cores: c["CORES"], Memory: c["MEMORY"], Disk: c["DISK"],
		Storage: c["STORAGE"], Template: c["TEMPLATE"], NAS: nasUses(h, c),
		Tailnet: c["TAILNET"] == "yes", TailnetOnly: b.repo.tailnetOnly(h),
		TailnetName: tailnetName(h, c), WebPort: c["WEB_PORT"]}
	ts, err := b.repo.HostTemplates(h)
	if err != nil {
		return spec, err
	}
	for _, t := range ts {
		spec.Services = append(spec.Services, t.Service)
	}
	return spec, nil
}

// nasUses: the NAS bind mounts (MPn=/mnt/nas/<app>,mp=...,ro=1) of a host.
func nasUses(host string, c ContainerConf) []state.NASUse {
	var out []state.NASUse
	for _, k := range []string{"MP0", "MP1", "MP2", "MP3"} {
		parts := strings.Split(c[k], ",")
		src := parts[0]
		if !strings.HasPrefix(src, nasRoot+"/") || filepath.Dir(src) != nasRoot {
			continue
		}
		u := state.NASUse{Host: host, App: filepath.Base(src), NodePath: src}
		for _, p := range parts[1:] {
			key, val, _ := strings.Cut(p, "=")
			switch key {
			case "mp":
				u.Path = val
			case "ro":
				u.ReadOnly = val == "1"
			}
		}
		out = append(out, u)
	}
	return out
}

// --- settings -------------------------------------------------------------------

// config: the settings, or an empty Config when there is no file yet.
func (b *backend) config() (*Config, bool, error) {
	c, err := loadConfig()
	if err != nil {
		return nil, false, err
	}
	if c == nil {
		return &Config{NFSOptions: defaultNFSOptions}, false, nil
	}
	return c, true, nil
}

func (b *backend) Settings() (state.Settings, error) {
	p, _ := configPath()
	c, exists, err := b.config()
	if err != nil {
		return state.Settings{Path: p}, err
	}
	apps, err := b.repo.NASApps()
	if err != nil {
		return state.Settings{Path: p}, err
	}
	return settingsFromConfig(p, exists, c, apps), nil
}

// settingsFromConfig: NAS_PATH_<KEY> overrides become per-app paths; keys
// no repo app maps to are the stale overrides.
func settingsFromConfig(path string, exists bool, c *Config, apps []string) state.Settings {
	s := state.Settings{Path: path, Exists: exists, PVEHost: c.PVEHost, NASServer: c.NASServer,
		NASExportBase: c.NASExportBase, NFSOptions: c.NFSOptions, NASPaths: map[string]string{}}
	for _, a := range apps {
		if p := c.NASPaths[nasPathKey(a)]; p != "" {
			s.NASPaths[a] = p
		}
	}
	s.APIURL, s.APIURLDefault = c.APIURL, defaultAPIURL(c.PVEHost)
	s.APITokenID, s.APITokenSet = c.APITokenID, c.APITokenSecret != ""
	s.APIFingerprint = c.APIFingerprint
	s.StaleOverrides = c.unusedNASPaths(apps)
	return s
}

// configFromSettings validates s and builds the Config to save. Stale
// overrides from old are kept while s still lists them.
func configFromSettings(s state.Settings, old *Config, apps []string) (*Config, []state.FieldError) {
	var errs []state.FieldError
	bad := func(f, m string) { errs = append(errs, state.FieldError{Field: f, Message: m}) }
	trimHost := func(v string) string {
		v = strings.TrimSpace(v)
		if h, ok := hostFromURL(v); ok {
			return h
		}
		return v
	}
	c := &Config{
		PVEHost:       trimHost(s.PVEHost),
		NASServer:     trimHost(s.NASServer),
		NASExportBase: strings.TrimRight(strings.TrimSpace(s.NASExportBase), "/"),
		NFSOptions:    strings.TrimSpace(s.NFSOptions),
	}
	switch {
	case c.PVEHost == "":
		bad(state.FieldPVEHost, "Give the host name or address of the Proxmox node nixlxc connects to, for example pve1 or 192.0.2.10.")
	case !validSSHTarget(c.PVEHost):
		bad(state.FieldPVEHost, "Use only a host name, an address or a Host alias from ~/.ssh/config, without a user name or port, for example pve1.")
	}
	if c.NASServer != "" && !validNASServer(c.NASServer) {
		bad(state.FieldNASServer, "Use the NAS's host name or LAN address, without http:// or a path, for example 192.0.2.5.")
	}
	switch {
	case c.NASExportBase == "" && c.NASServer != "":
		bad(state.FieldNASExportBase, "Give the NFS path of the parent dataset that holds one dataset per app, for example /mnt/tank/data.")
	case c.NASExportBase != "" && !validNASExport(c.NASExportBase):
		bad(state.FieldNASExportBase, "Use an absolute path made of letters, digits, dots, dashes, underscores and slashes, for example /mnt/tank/data.")
	}
	if c.NASServer == "" && c.NASExportBase != "" {
		bad(state.FieldNASServer, "Give the NAS's address too, or clear the export base path.")
	}
	if c.NFSOptions == "" {
		c.NFSOptions = defaultNFSOptions
	} else if !validNFSOptions(c.NFSOptions) {
		bad(state.FieldNFSOptions, "Use comma-separated mount options without spaces, for example "+defaultNFSOptions+".")
	}
	known := map[string]bool{}
	for _, a := range apps {
		known[a] = true
	}
	appNames := make([]string, 0, len(s.NASPaths))
	for a := range s.NASPaths {
		appNames = append(appNames, a)
	}
	sort.Strings(appNames)
	for _, a := range appNames {
		p := strings.TrimRight(strings.TrimSpace(s.NASPaths[a]), "/")
		f := state.FieldNASPathPrefix + a
		switch {
		case p == "":
			// cleared: back to the default
		case !known[a]:
			bad(f, "No host in the repo mounts an app called "+a+", so it can't have a custom path.")
		case !validNASExport(p):
			bad(f, "Use an absolute path made of letters, digits, dots, dashes, underscores and slashes, for example /mnt/tank/media/"+a+".")
		default:
			c.setNASPath(a, p)
		}
	}
	keep := map[string]bool{}
	for _, k := range s.StaleOverrides {
		keep[k] = true
	}
	if old != nil {
		for _, k := range old.unusedNASPaths(apps) {
			if keep[k] {
				if c.NASPaths == nil {
					c.NASPaths = map[string]string{}
				}
				suffix := strings.TrimPrefix(k, nasPathPrefix)
				c.NASPaths[suffix] = old.NASPaths[suffix]
			}
		}
	}
	errs = append(errs, apiSettingsInto(c, s, old)...)
	if len(errs) > 0 {
		return nil, errs
	}
	if err := c.validate(); err != nil {
		return nil, []state.FieldError{{Field: state.FieldPVEHost, Message: "The settings could not be validated: " + err.Error() + "."}}
	}
	return c, nil
}

func (b *backend) SaveSettings(s state.Settings) ([]state.FieldError, error) {
	old, _, err := b.config()
	if err != nil {
		// An unreadable file is replaced, but its stale overrides are lost.
		old = nil
	}
	apps, err := b.repo.NASApps()
	if err != nil {
		return nil, err
	}
	c, ferrs := configFromSettings(s, old, apps)
	if len(ferrs) > 0 {
		return ferrs, nil
	}
	if _, err := saveConfig(c); err != nil {
		return nil, err
	}
	return nil, nil
}

// --- cluster ------------------------------------------------------------------

// cluster: the connection for the current settings, with the entry node's
// master open. A login that would have to ask is a *state.LoginNeeded.
func (b *backend) cluster(ctx context.Context) (*Cluster, error) {
	cfg, _, err := b.config()
	if err != nil {
		return nil, err
	}
	if cfg.PVEHost == "" {
		return nil, errors.New("there is no Proxmox entry node in the settings yet. Set it in Settings first")
	}
	if err := requireCmds("ssh"); err != nil {
		return nil, err
	}
	b.mu.Lock()
	if b.cl == nil || b.clKey != cfg.PVEHost {
		b.cl, b.clKey = newCluster(cfg, b.interactive), cfg.PVEHost
	}
	cl := b.cl
	b.mu.Unlock()
	if err := cl.connect(ctx); err != nil {
		return nil, err
	}
	return cl, nil
}

// Cluster reads the cluster view. With an API token in the settings it
// goes through the Proxmox API only, and needs no SSH at all; otherwise
// through pvesh over root SSH. A failed API read does not fall back to
// SSH: the error (a *state.APIError) says what is wrong, and the snapshot
// returned with it has Transport set to TransportAPI and the same reason
// in TransportNote. Falling back would bring back the root login the token
// is there to avoid, and could paper over a certificate that changed.
func (b *backend) Cluster(ctx context.Context) (state.ClusterSnapshot, error) {
	snap := state.ClusterSnapshot{At: time.Now(), Transport: state.TransportSSH}
	inv, err := b.Inventory()
	if err != nil {
		return snap, err
	}
	cfg, _, err := b.config()
	if err != nil {
		return snap, err
	}
	if cfg.apiConfigured() {
		snap.Transport = state.TransportAPI
		err := b.clusterViaAPI(ctx, cfg, inv, &snap)
		var ae *state.APIError
		if errors.As(err, &ae) {
			snap.TransportNote = ae.Reason
		}
		return snap, err
	}
	cl, err := b.cluster(ctx)
	if err != nil {
		return snap, err
	}
	snap.EntryNode = cl.entry()
	if err := cl.refreshCtx(ctx); err != nil {
		return snap, err
	}
	nodes, err := cl.nodesCtx(ctx)
	if err != nil {
		return snap, err
	}
	snap.Nodes = stateNodes(nodes, snap.EntryNode)
	return snap, fillHosts(ctx, cl, cl.index(), inv, &snap)
}

// apiClient: the API client for the current settings (one is kept, so
// connections are reused).
func (b *backend) apiClient(cfg *Config) (*pveAPI, error) {
	// A digest, so the secret isn't kept in a second, printable place.
	sum := sha256.Sum256([]byte(strings.Join([]string{cfg.apiURL(), cfg.APITokenID, string(cfg.APITokenSecret), cfg.APIFingerprint}, "\x00")))
	key := hex.EncodeToString(sum[:])
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.api != nil && b.apiKey == key {
		return b.api, nil
	}
	a, err := newPVEAPI(cfg)
	if err != nil {
		return nil, err
	}
	if b.api != nil {
		b.api.close()
	}
	b.api, b.apiKey = a, key
	return a, nil
}

func (b *backend) clusterViaAPI(ctx context.Context, cfg *Config, inv state.Inventory, snap *state.ClusterSnapshot) error {
	a, err := b.apiClient(cfg)
	if err != nil {
		return err
	}
	note, err := a.checkPrivileges(ctx)
	if err != nil {
		return err
	}
	res, err := a.resourcesJSON(ctx)
	if err != nil {
		return err
	}
	ix, err := parseResources(res)
	if err != nil {
		return err
	}
	nd, err := a.nodesJSON(ctx)
	if err != nil {
		return err
	}
	nodes, err := parseNodes(nd)
	if err != nil {
		return err
	}
	entry, enote := a.entryNode(ctx, nd, cfg.PVEHost, nodes)
	snap.EntryNode = entry
	snap.Nodes = stateNodes(nodes, entry)
	snap.TransportNote = strings.TrimSpace(note + " " + enote)
	return fillHosts(ctx, a, ix, inv, snap)
}

// fillHosts: one HostState per inventory host, from the container index and
// each deployed container's config (for its NAS mounts).
func fillHosts(ctx context.Context, src clusterSource, ix *Index, inv state.Inventory, snap *state.ClusterSnapshot) error {
	unreadable := 0
	for _, h := range inv.Hosts {
		hs := state.HostState{Name: h.Name}
		ct, ok, ferr := ix.Find(h.Name)
		switch {
		case ferr != nil:
			hs.Conflict = sentence(ferr.Error()) + " Remove the extra containers in Proxmox before acting on this host."
		case ok:
			hs.Deployed, hs.VMID, hs.Node, hs.Status = true, ct.VMID, ct.Node, ct.Status
		}
		var srcs []string
		attachKnown := false
		if hs.Deployed && len(h.NAS) > 0 {
			out, err := src.ctConfigJSON(ctx, ct.Node, ct.VMID)
			switch {
			case err == nil:
				if s, err := parseCTMounts(out); err == nil {
					srcs, attachKnown = s, true
				}
			case errors.Is(err, state.ErrCancelled):
				return err
			default:
				var ae *state.APIError
				if errors.As(err, &ae) && ae.Kind == state.APIFingerprintMismatch {
					return err
				}
				unreadable++
			}
		}
		for _, u := range h.NAS {
			m := state.MountState{NASUse: u}
			if attachKnown {
				m.Attached = triOf(contains(srcs, u.NodePath))
			}
			hs.Mounts = append(hs.Mounts, m)
		}
		snap.Hosts = append(snap.Hosts, hs)
	}
	if unreadable > 0 && snap.Transport == state.TransportAPI {
		snap.TransportNote = strings.TrimSpace(snap.TransportNote + fmt.Sprintf(" The configuration of %d container(s) could not be read, so whether their NAS mounts are attached is unknown.", unreadable))
	}
	return nil
}

func stateNodes(nodes []Node, entry string) []state.Node {
	var out []state.Node
	for _, n := range nodes {
		out = append(out, state.Node{Name: n.Name, Online: n.Online, Entry: n.Name == entry})
	}
	return out
}

func triOf(b bool) state.Tri {
	if b {
		return state.Yes
	}
	return state.No
}

// sentence: an error message as a sentence (capital first letter, full stop).
func sentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}
	s = strings.ToUpper(s[:1]) + s[1:]
	if !strings.HasSuffix(s, ".") && !strings.HasSuffix(s, "?") && !strings.HasSuffix(s, "!") {
		s += "."
	}
	return s
}

func (b *backend) Connect(ctx context.Context, node string) error {
	fe := b.frontend()
	if fe == nil {
		return errors.New("nothing is attached that could hand the terminal to ssh")
	}
	cfg, _, err := b.config()
	if err != nil {
		return err
	}
	if cfg.PVEHost == "" {
		return errors.New("there is no Proxmox entry node in the settings yet. Set it in Settings first")
	}
	if node != "" && node != cfg.PVEHost && !validNode(node) {
		return fmt.Errorf("%q is not a valid node name", printable(node))
	}
	b.mu.Lock()
	if b.cl == nil || b.clKey != cfg.PVEHost {
		b.cl, b.clKey = newCluster(cfg, b.interactive), cfg.PVEHost
	}
	cl := b.cl
	b.mu.Unlock()
	if node == cfg.PVEHost {
		node = ""
	}
	return cl.Connect(ctx, fe, node)
}

func (b *backend) Tailnet(ctx context.Context, host string) (state.TailnetState, error) {
	ts := state.TailnetState{Host: host}
	if err := b.repo.ValidateHost(host); err != nil {
		return ts, err
	}
	cl, err := b.cluster(ctx)
	if err != nil {
		return ts, err
	}
	if err := cl.refreshCtx(ctx); err != nil {
		return ts, err
	}
	ct, ok, err := cl.index().Find(host)
	if err != nil {
		return ts, err
	}
	if !ok {
		return ts, fmt.Errorf("%s is not deployed", host)
	}
	if ct.Status != "running" {
		return ts, fmt.Errorf("%s's container %s is not running (%s)", host, ct.VMID, ct.Status)
	}
	var out strings.Builder
	err = cl.run(ct.Node, ctCommand(ct.VMID, "tailscale status --json --peers=false"), cmdOpts{ctx: ctx, stdout: &out, stderr: io.Discard})
	if errors.Is(err, state.ErrCancelled) {
		return ts, err
	}
	var ln *state.LoginNeeded
	if errors.As(err, &ln) {
		return ts, err
	}
	st, name := "Unknown", ""
	if err == nil {
		st, name = parseTSStatus([]byte(out.String()))
	}
	ts.State, ts.Name = st, name
	switch st {
	case "Running":
		ts.Joined = state.Yes
	case "Unknown":
		ts.Joined = state.Unknown
	default:
		ts.Joined = state.No
	}
	return ts, nil
}

// --- Proton Pass session ------------------------------------------------------

func (b *backend) Session() state.Role {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.role
}

// TokenHelp: the line-mode help, without its two-space margin (the UI
// draws its own).
func (b *backend) TokenHelp(r state.Role) string {
	lines := strings.Split(strings.Trim(tokenHelp(string(r)), "\n"), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimPrefix(l, "  ")
	}
	return strings.Join(lines, "\n")
}

func (b *backend) Login(ctx context.Context, role state.Role, token string) error {
	if role != state.Viewer && role != state.Editor {
		return fmt.Errorf("unknown role %q", printable(string(role)))
	}
	tok := []byte(token)
	defer wipe(tok)
	b.passMu.Lock()
	defer b.passMu.Unlock()
	p, err := passLoginToken(ctx, string(role), tok)
	if err != nil {
		return err
	}
	b.setSession(p, role, true)
	return nil
}

// LoginWeb: pass-cli's own browser login, on the frontend's terminal. passMu
// is only taken once it is done: the user may take minutes.
func (b *backend) LoginWeb(ctx context.Context) error {
	fe := b.frontend()
	if fe == nil {
		return errors.New("nothing is attached that could hand the terminal to pass-cli")
	}
	p, err := passLoginWeb(func(c *exec.Cmd) error {
		return fe.RunInTerminal(c, "Open the link below in your browser and log in to Proton. If your account has an extra password, pass-cli asks for it here afterwards. Ctrl-C cancels the login.")
	})
	if err != nil {
		return err
	}
	b.passMu.Lock()
	defer b.passMu.Unlock()
	b.setSession(p, state.Editor, false)
	return nil
}

// setSession replaces the session. Callers hold passMu.
func (b *backend) setSession(p *PassSession, role state.Role, token bool) {
	b.mu.Lock()
	old := b.pass
	b.pass, b.role, b.passToken = p, role, token
	b.mu.Unlock()
	old.Close()
}

// distrustToken: a write was refused, so a token that was said to be an
// editor one probably isn't. The next write asks for a login again.
func (b *backend) distrustToken(p *PassSession) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pass == p && b.passToken {
		b.role = state.Viewer
	}
}

func (b *backend) Logout() {
	b.passMu.Lock()
	defer b.passMu.Unlock()
	b.setSession(nil, state.NoRole, false)
}

// session: the current Proton Pass session, if it has at least role.
// Callers hold passMu while they use it.
func (b *backend) session(role state.Role) (*PassSession, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pass == nil {
		return nil, errors.New("there is no Proton Pass session. Log in first")
	}
	if role == state.Editor && b.role != state.Editor {
		return nil, errors.New("this has to write to Proton Pass, but the current login can only read. Log in again")
	}
	return b.pass, nil
}

// lineLogin (line mode): make sure there is a session with at least role,
// logging in with the browser or with a token.
func (b *backend) lineLogin(role state.Role) error {
	if role == state.NoRole {
		return nil
	}
	if cur := b.Session(); cur == state.Editor || cur == role {
		return nil
	}
	p, web, err := passLogin(string(role))
	if err != nil {
		return err
	}
	if web {
		role = state.Editor
	}
	b.passMu.Lock()
	defer b.passMu.Unlock()
	b.setSession(p, role, !web)
	return nil
}

// --- Proxmox API (state.APIBackend) ---------------------------------------------

func (b *backend) APITokenHelp() string { return strings.Trim(apiTokenHelp(), "\n") }

func (b *backend) ProbeAPI(ctx context.Context, s state.Settings) (state.APIProbe, error) {
	old, _, err := b.config()
	if err != nil {
		old = &Config{NFSOptions: defaultNFSOptions}
	}
	c := old.clone()
	if h := strings.TrimSpace(s.PVEHost); h != "" {
		if hh, ok := hostFromURL(h); ok {
			h = hh
		}
		if !validSSHTarget(h) {
			return state.APIProbe{Problem: "The Proxmox entry node is not valid yet. Fix it first."}, nil
		}
		c.PVEHost = h
	}
	c.APIURL, c.APIFingerprint = "", ""
	if ferrs := apiSettingsInto(c, s, old); len(ferrs) > 0 {
		var msgs []string
		for _, f := range ferrs {
			msgs = append(msgs, f.Message)
		}
		return state.APIProbe{URL: c.apiURL(), Problem: strings.Join(msgs, " ")}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return probeAPI(ctx, c), nil
}

// --- an ended Proton Pass session -------------------------------------------------

// errSessionEnded: pass-cli no longer accepts the session.
var errSessionEnded = errors.New("the Proton Pass session has ended, probably because it expired or was revoked. Log in again")

// sessionEnded is called with what a pass-cli read or write returned. When
// that failed because the session itself is gone (pass-cli info fails too),
// the session is dropped, so the UI asks for a login next time instead
// of failing the same way again, and the error says so. Callers hold passMu.
func (b *backend) sessionEnded(p *PassSession, err error) error {
	if err == nil || p == nil || errors.Is(err, state.ErrCancelled) {
		return err
	}
	if runCmd("pass-cli", []string{"info"}, cmdOpts{env: p.env(), stdout: io.Discard, stderr: io.Discard}) == nil {
		return err
	}
	b.mu.Lock()
	if b.pass == p {
		b.pass, b.role = nil, state.NoRole
	}
	b.mu.Unlock()
	p.Close()
	return errSessionEnded
}
