// Package fakebackend is a state.Backend with made-up data in every state the
// UI has to show, for the demo and the tests. It never touches the network:
// "logging in to a node" runs a harmless local shell command.
package fakebackend

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KleinDev0/NixOS/cli/state"
)

// Options shape the scenario.
type Options struct {
	// Delay scales every pause (reads and plan stages). 0 means no pauses
	// at all, for tests; 1 is the demo's pace.
	Delay float64
	// FirstRun: there is no settings file yet.
	FirstRun bool
	// PassCLILogin: pass-cli itself is logged in on the computer.
	PassCLILogin bool
	// EntryNeedsLogin: reading the cluster needs a login to the entry node
	// until Connect("") has been called.
	EntryNeedsLogin bool
	// Session to start with.
	Session state.Role
	// TerminalCommand is what Connect hands to the frontend's terminal. The
	// default asks for a pretend password with a local shell.
	TerminalCommand func(node string) *exec.Cmd
	// API is the Proxmox API scenario: "" (no token set; the cluster is
	// read over SSH), "ok" (a token and the right pin: read through the
	// API), "mismatch" (the pinned fingerprint is not the server's),
	// "untrusted" (a token but no pin) or "rejected" (the server refuses
	// the token).
	API string
	// TLSDone: how many steps of the certificates' setup are done.
	TLSDone int
	// CAKey adds the item with the CA's key, which only the Certs tab can
	// make. It is missing until two steps of the setup are done.
	CAKey bool
}

// The pretend API server's certificate, and an older one.
const (
	FakeFingerprint = "3A:7F:10:C2:9B:44:E1:08:5D:6A:F3:21:BC:90:7E:4F:12:A8:D5:63:0C:9E:F7:B1:28:44:6D:E0:93:5A:C7:1B"
	OldFingerprint  = "99:01:AB:CD:EF:23:45:67:89:AB:CD:EF:01:23:45:67:89:AB:CD:EF:01:23:45:67:89:AB:CD:EF:01:23:45:67"
	// FakeTokenSecret is the secret the pretend server accepts.
	FakeTokenSecret = "0f6c2a3e-5b7d-4c1e-9a2f-8d3b6e4c1a70"
)

// Fake implements state.Backend and state.APIBackend.
type Fake struct {
	mu   sync.Mutex
	opts Options
	fe   state.Frontend

	settings      state.Settings
	stale         []string // custom path keys for apps no host uses
	tlsDone       int
	apiSecret     string // the stored token secret; never handed out
	session       state.Role
	entryLoggedIn bool
	loggedIn      map[string]bool // nodes logged in to
	cluster       map[string]*hostRT
	tail          map[string]state.TailnetState
	nasNode       map[string]map[string]state.NASNodeState // app -> node -> state (for pve1, pve2)
	exported      map[string]state.Tri
	items         []state.ItemAudit
	offMu         sync.Mutex // guards the two below: Inventory is also called with mu held
	hostSet       map[string]state.HostSettings
	deployed      map[string]state.HostSettings

	// LoginErr and SaveErr make the next LoginWeb or SaveSecret fail once.
	LoginErr, SaveErr error

	// Calls records the backend calls, for tests.
	Calls []string
}

var (
	_ state.Backend    = (*Fake)(nil)
	_ state.APIBackend = (*Fake)(nil)
)

type hostRT struct {
	deployed bool
	conflict string
	vmid     string
	node     string
	status   string
	attached map[string]state.Tri
}

// New returns a Fake with the standard scenario.
func New(o Options) *Fake {
	f := &Fake{opts: o, session: o.Session, loggedIn: map[string]bool{}, hostSet: map[string]state.HostSettings{}, deployed: map[string]state.HostSettings{}}
	f.entryLoggedIn = !o.EntryNeedsLogin
	f.settings = state.Settings{
		Path:          "~/.config/nixlxc/config",
		Exists:        !o.FirstRun,
		PVEHost:       "pve1.example.invalid",
		NASServer:     "nas.example.invalid",
		NASExportBase: "/mnt/tank/apps",
		NFSOptions:    "",
		NASPaths:      map[string]string{"backups": "/mnt/tank/backups/vaultwarden"},
	}
	f.stale = []string{"NAS_PATH_OLDPHOTOS"}
	switch o.API {
	case "ok", "rejected":
		f.settings.APITokenID, f.apiSecret, f.settings.APIFingerprint = "nixlxc@pve!dashboard", FakeTokenSecret, FakeFingerprint
	case "mismatch":
		f.settings.APITokenID, f.apiSecret, f.settings.APIFingerprint = "nixlxc@pve!dashboard", FakeTokenSecret, OldFingerprint
	case "untrusted":
		f.settings.APITokenID, f.apiSecret = "nixlxc@pve!dashboard", FakeTokenSecret
	}
	if o.FirstRun {
		f.settings = state.Settings{Path: "~/.config/nixlxc/config", NASPaths: map[string]string{}}
		f.stale = nil
	}
	f.cluster = map[string]*hostRT{
		"immich":      {deployed: true, vmid: "110", node: "pve1", status: "running", attached: map[string]state.Tri{"photos": state.Yes}},
		"jellyfin":    {deployed: true, vmid: "111", node: "pve2", status: "running", attached: map[string]state.Tri{"media": state.Yes, "music": state.Yes}},
		"music":       {deployed: true, vmid: "112", node: "pve1", status: "stopped", attached: map[string]state.Tri{"music": state.No}},
		"nextcloud":   {deployed: true, conflict: "Two containers are named nextcloud: 113 on pve1 and 140 on pve2.", attached: map[string]state.Tri{}},
		"paperless":   {attached: map[string]state.Tri{}},
		"vaultwarden": {deployed: true, vmid: "114", node: "pve2", status: "running", attached: map[string]state.Tri{"backups": state.Yes}},
		"gitea":       {attached: map[string]state.Tri{}},
	}
	f.tail = map[string]state.TailnetState{
		"immich":      {Host: "immich", Joined: state.Yes, State: "Running", Name: "immich.tailnet.example.invalid"},
		"jellyfin":    {Host: "jellyfin", Joined: state.Yes, State: "Running", Name: "jellyfin.tailnet.example.invalid"},
		"vaultwarden": {Host: "vaultwarden", Joined: state.No, State: "NeedsLogin"},
	}
	ok := func(app string) state.NASNodeState {
		return state.NASNodeState{Checked: true, Unit: state.UnitCurrent, Mounted: true, Source: "nas.example.invalid:" + f.export(app), SourceMatches: true, Marker: state.Yes}
	}
	f.nasNode = map[string]map[string]state.NASNodeState{}
	for _, a := range []string{"photos", "media", "music", "documents", "nextcloud", "backups"} {
		f.nasNode[a] = map[string]state.NASNodeState{"pve1": ok(a), "pve2": ok(a)}
	}
	set := func(app, node string, fn func(*state.NASNodeState)) {
		s := f.nasNode[app][node]
		fn(&s)
		f.nasNode[app][node] = s
	}
	set("media", "pve2", func(s *state.NASNodeState) { s.Marker = state.No })
	set("music", "pve1", func(s *state.NASNodeState) { s.Unit = state.UnitStale })
	set("documents", "pve1", func(s *state.NASNodeState) { *s = state.NASNodeState{Checked: true, Unit: state.UnitMissing} })
	set("documents", "pve2", func(s *state.NASNodeState) { *s = state.NASNodeState{Checked: true, Unit: state.UnitMissing} })
	set("nextcloud", "pve1", func(s *state.NASNodeState) {
		s.Source = "nas.example.invalid:/mnt/tank/old/nextcloud"
		s.SourceMatches = false
	})
	set("backups", "pve1", func(s *state.NASNodeState) { s.Mounted = false; s.Marker = state.Unknown; s.Source = "" })
	f.exported = map[string]state.Tri{
		"photos": state.Yes, "media": state.Yes, "music": state.Yes,
		"documents": state.No, "nextcloud": state.Unknown, "backups": state.Yes,
	}
	f.items = f.auditData()
	return f
}

func (f *Fake) export(app string) string {
	if p, ok := f.settings.NASPaths[app]; ok {
		return p
	}
	return strings.TrimRight(f.settings.NASExportBase, "/") + "/" + app
}

func (f *Fake) pause(ctx context.Context, d time.Duration) error {
	if f.opts.Delay <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(time.Duration(float64(d) * f.opts.Delay))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return state.ErrCancelled
	case <-t.C:
		return nil
	}
}

func (f *Fake) record(s string) {
	f.mu.Lock()
	f.Calls = append(f.Calls, s)
	f.mu.Unlock()
}

// --- the repo ---------------------------------------------------------------

var specs = []state.HostSpec{
	{Name: "gitea", Cores: "2", Memory: "2048", Disk: "16", Storage: "local-lvm", Template: "nixos-lxc"},
	{Name: "immich", Cores: "4", Memory: "8192", Disk: "32", Storage: "local-lvm", Template: "nixos-lxc",
		NAS: []state.NASUse{{Host: "immich", App: "photos", NodePath: "/mnt/nas/photos", Path: "/mnt/photos"}}},
	{Name: "jellyfin", Cores: "4", Memory: "4096", Disk: "24", Storage: "local-lvm", Template: "nixos-lxc",
		NAS: []state.NASUse{
			{Host: "jellyfin", App: "media", NodePath: "/mnt/nas/media", Path: "/mnt/media", ReadOnly: true},
			{Host: "jellyfin", App: "music", NodePath: "/mnt/nas/music", Path: "/mnt/music", ReadOnly: true},
		}},
	{Name: "music", Cores: "1", Memory: "1024", Disk: "8", Storage: "local-lvm", Template: "nixos-lxc",
		NAS: []state.NASUse{{Host: "music", App: "music", NodePath: "/mnt/nas/music", Path: "/srv/music"}}},
	{Name: "nextcloud", Cores: "2", Memory: "4096", Disk: "32", Storage: "local-lvm", Template: "nixos-lxc",
		NAS: []state.NASUse{{Host: "nextcloud", App: "nextcloud", NodePath: "/mnt/nas/nextcloud", Path: "/var/lib/nextcloud/data"}}},
	{Name: "paperless", Cores: "2", Memory: "2048", Disk: "16", Storage: "local-lvm", Template: "nixos-lxc",
		NAS: []state.NASUse{{Host: "paperless", App: "documents", NodePath: "/mnt/nas/documents", Path: "/var/lib/paperless/media"}}},
	{Name: "vaultwarden", Cores: "1", Memory: "1024", Disk: "8", Storage: "local-lvm", Template: "nixos-lxc",
		NAS: []state.NASUse{{Host: "vaultwarden", App: "backups", NodePath: "/mnt/nas/backups", Path: "/var/backup/vaultwarden"}}},
}

func (f *Fake) Attach(fe state.Frontend) {
	f.mu.Lock()
	f.fe = fe
	f.mu.Unlock()
}

func (f *Fake) Inventory() (state.Inventory, error) {
	inv := state.Inventory{RepoRoot: "/src/nixos-configs"}
	apps := map[string]bool{}
	for _, h := range specs {
		h.Services = []string{h.Name, "tailscale"}
		s := f.hostSettings(h.Name)
		h.Tailnet, h.TailnetName, h.WebPort, h.TailnetOnly = s.Tailnet, s.TailnetName, s.WebPort, h.Name == "immich"
		inv.Hosts = append(inv.Hosts, h)
		for _, u := range h.NAS {
			apps[u.App] = true
		}
	}
	for a := range apps {
		inv.NASApps = append(inv.NASApps, a)
	}
	sort.Strings(inv.NASApps)
	return inv, nil
}

func (f *Fake) Settings() (state.Settings, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.settingsLocked(), nil
}

func (f *Fake) settingsLocked() state.Settings {
	s := f.settings
	s.NASPaths = map[string]string{}
	for k, v := range f.settings.NASPaths {
		s.NASPaths[k] = v
	}
	s.StaleOverrides = append([]string(nil), f.stale...)
	sort.Strings(s.StaleOverrides)
	s.APIURLDefault = ""
	if s.PVEHost != "" {
		s.APIURLDefault = "https://" + s.PVEHost + ":8006"
	}
	s.APITokenSet = f.apiSecret != ""
	s.APITokenSecret, s.APITokenClear = "", false
	return s
}

// uuidLike: what a Proxmox token secret looks like.
func uuidLike(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, r := range s {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			if !strings.ContainsRune("0123456789abcdefABCDEF", r) {
				return false
			}
		}
	}
	return true
}

func (f *Fake) SaveSettings(s state.Settings) ([]state.FieldError, error) {
	f.record("SaveSettings")
	var errs []state.FieldError
	if strings.TrimSpace(s.PVEHost) == "" || strings.ContainsAny(s.PVEHost, " /") {
		errs = append(errs, state.FieldError{Field: state.FieldPVEHost, Message: "Give the address or name of one Proxmox node, for example pve1.example.invalid, without spaces or slashes."})
	}
	if s.NASServer != "" && strings.ContainsAny(s.NASServer, " /") {
		errs = append(errs, state.FieldError{Field: state.FieldNASServer, Message: "Give the NAS's address or name, for example nas.example.invalid, without spaces or slashes."})
	}
	if s.NASExportBase != "" && !strings.HasPrefix(s.NASExportBase, "/") {
		errs = append(errs, state.FieldError{Field: state.FieldNASExportBase, Message: "The base path must be absolute: it starts with a slash, like /mnt/tank/apps."})
	}
	for app, p := range s.NASPaths {
		if !strings.HasPrefix(p, "/") {
			errs = append(errs, state.FieldError{Field: state.FieldNASPathPrefix + app, Message: "A custom path must be absolute: it starts with a slash, like /mnt/tank/" + app + "."})
		}
	}
	f.mu.Lock()
	secret := f.apiSecret
	oldID := f.settings.APITokenID
	f.mu.Unlock()
	id := strings.TrimSpace(s.APITokenID)
	if s.APITokenClear {
		id, secret = "", ""
	} else {
		if v := strings.TrimSpace(s.APITokenSecret); v != "" {
			secret = v
		} else if id != oldID {
			secret = ""
		}
		if id != "" && !strings.Contains(id, "@") || strings.Contains(id, " ") {
			errs = append(errs, state.FieldError{Field: state.FieldAPITokenID, Message: "Give the full token ID as Proxmox shows it, user@realm!name, for example nixlxc@pve!dashboard."})
		}
		switch {
		case secret != "" && !uuidLike(secret):
			secret = ""
			errs = append(errs, state.FieldError{Field: state.FieldAPITokenSecret, Message: "Paste the secret exactly as Proxmox showed it when the token was created: a UUID like xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx."})
		case id != "" && secret == "":
			errs = append(errs, state.FieldError{Field: state.FieldAPITokenSecret, Message: "Paste the token's secret. Proxmox shows it only once, when the token is created; if it is lost, create a new token."})
		}
	}
	fp := strings.TrimSpace(s.APIFingerprint)
	if fp != "" && len(strings.ReplaceAll(fp, ":", "")) != 64 {
		errs = append(errs, state.FieldError{Field: state.FieldAPIFingerprint, Message: "Use the certificate's SHA-256 fingerprint: 32 two-digit hex numbers separated by colons."})
	}
	if len(errs) > 0 {
		return errs, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	old := f.settings
	f.settings = state.Settings{
		Path: old.Path, Exists: true,
		PVEHost: s.PVEHost, NASServer: s.NASServer, NASExportBase: s.NASExportBase, NFSOptions: s.NFSOptions,
		NASPaths:   map[string]string{},
		APITokenID: id, APIFingerprint: strings.ToUpper(fp),
	}
	if u := strings.TrimSpace(s.APIURL); u != "" && u != s.APIURLDefault {
		f.settings.APIURL = u
	}
	f.apiSecret = secret
	for k, v := range s.NASPaths {
		f.settings.NASPaths[k] = v
	}
	var keep []string
	for _, k := range f.stale {
		for _, x := range s.StaleOverrides {
			if x == k {
				keep = append(keep, k)
			}
		}
	}
	f.stale = keep
	return nil, nil
}

// --- the cluster ------------------------------------------------------------

var nodes = []state.Node{{Name: "pve1", Online: true, Entry: true}, {Name: "pve2", Online: true}, {Name: "pve3", Online: false}}

func (f *Fake) Cluster(ctx context.Context) (state.ClusterSnapshot, error) {
	f.record("Cluster")
	if err := f.pause(ctx, 900*time.Millisecond); err != nil {
		return state.ClusterSnapshot{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.apiSecret != "" {
		snap := state.ClusterSnapshot{At: time.Now(), Transport: state.TransportAPI}
		url := f.settingsLocked().APIURLDefault
		if f.settings.APIURL != "" {
			url = f.settings.APIURL
		}
		var ae *state.APIError
		switch {
		case f.settings.APIFingerprint == "":
			ae = &state.APIError{Kind: state.APIUntrusted, URL: url, Reason: "The certificate " + url + " presents is not signed by a certificate authority this machine trusts, and no fingerprint is pinned, so the token was not sent. Test the connection in Settings and pin the fingerprint after comparing it with the node's own."}
		case strings.ReplaceAll(f.settings.APIFingerprint, ":", "") != strings.ReplaceAll(FakeFingerprint, ":", ""):
			ae = &state.APIError{Kind: state.APIFingerprintMismatch, URL: url, Reason: "The certificate " + url + " presents does NOT match the pinned fingerprint, so the token was not sent. Either the certificate was reissued, or something is intercepting the connection. Compare the fingerprint with the node's own before pinning it again."}
		case f.opts.API == "rejected":
			ae = &state.APIError{Kind: state.APIUnauthorized, URL: url, Reason: "The Proxmox API rejected the token " + f.settings.APITokenID + ": it is wrong, was deleted, or has expired."}
		}
		if ae != nil {
			snap.TransportNote = ae.Reason
			return snap, fmt.Errorf("reading the cluster: %w", ae)
		}
		f.fillHosts(&snap)
		return snap, nil
	}
	if !f.entryLoggedIn {
		return state.ClusterSnapshot{Transport: state.TransportSSH}, fmt.Errorf("reading the cluster: %w", &state.LoginNeeded{Node: "pve1", Reason: "pve1 asks for root's password, because no SSH key is set up for it."})
	}
	snap := state.ClusterSnapshot{At: time.Now(), Transport: state.TransportSSH}
	f.fillHosts(&snap)
	return snap, nil
}

func (f *Fake) fillHosts(snap *state.ClusterSnapshot) {
	snap.EntryNode, snap.Nodes = "pve1", nodes
	for _, h := range specs {
		rt := f.cluster[h.Name]
		hs := state.HostState{Name: h.Name, Deployed: rt.deployed, Conflict: rt.conflict, VMID: rt.vmid, Node: rt.node, Status: rt.status}
		for _, u := range h.NAS {
			a := state.Unknown
			if rt.deployed && rt.conflict == "" {
				a = rt.attached[u.App]
				if a == state.Unknown {
					a = state.No
				}
			}
			hs.Mounts = append(hs.Mounts, state.MountState{NASUse: u, Attached: a})
		}
		snap.Hosts = append(snap.Hosts, hs)
	}
}

// --- the Proxmox API (state.APIBackend) ---------------------------------------

func (f *Fake) APITokenHelp() string {
	return "How to create a read-only Proxmox API token (the demo's own text)\n\n" +
		"The token needs only the VM.Audit privilege on /vms. On any node, as root:\n\n" +
		"  pveum role add NixlxcRead --privs \"VM.Audit\"\n" +
		"  pveum user add nixlxc@pve\n" +
		"  pveum acl modify /vms --users nixlxc@pve --roles NixlxcRead\n" +
		"  pveum user token add nixlxc@pve dashboard --privsep 1\n" +
		"  pveum acl modify /vms --tokens 'nixlxc@pve!dashboard' --roles NixlxcRead\n\n" +
		"Proxmox shows the secret only once. Paste it into Settings right away.\n\n" +
		"The certificate: compare the fingerprint the server presents with the node's own (the node, System, Certificates) before pinning it.\n\n" +
		"In this demo the server's fingerprint is " + FakeFingerprint + " and it accepts any token secret shaped like a UUID (xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx) except one that starts with 00000000."
}

func (f *Fake) ProbeAPI(ctx context.Context, s state.Settings) (state.APIProbe, error) {
	f.record("ProbeAPI")
	if err := f.pause(ctx, 700*time.Millisecond); err != nil {
		return state.APIProbe{}, err
	}
	f.mu.Lock()
	stored, storedID := f.apiSecret, f.settings.APITokenID
	f.mu.Unlock()
	p := state.APIProbe{URL: strings.TrimSpace(s.APIURL)}
	if p.URL == "" {
		p.URL = s.APIURLDefault
	}
	if p.URL == "" {
		p.Problem = "There is no API address yet. Set the Proxmox entry node, or the API address."
		return p, nil
	}
	if strings.Contains(p.URL, "unreachable") {
		p.Problem = "Can't open a TLS connection to " + p.URL + ". Check that the node is up and that the address and port are right."
		return p, nil
	}
	p.Fingerprint = FakeFingerprint
	p.Subject = "CN=pve1.example.invalid,OU=PVE Cluster Node,O=Proxmox Virtual Environment"
	p.Issuer = "CN=Proxmox Virtual Environment,OU=demo,O=PVE Cluster Manager CA"
	p.NotAfter = time.Date(2028, 3, 1, 12, 0, 0, 0, time.UTC)
	pin := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(s.APIFingerprint), ":", ""))
	switch {
	case pin == "":
		p.Problem = "This certificate is not signed by a certificate authority this machine trusts (Proxmox uses a self-signed one by default), so the token was not sent. Compare the fingerprint shown here with the one on the node itself; if they match, pin it."
		return p, nil
	case pin != strings.ReplaceAll(FakeFingerprint, ":", ""):
		p.Problem = "WARNING: the certificate " + p.URL + " presents does NOT match the pinned fingerprint, so the token was not sent."
		return p, nil
	}
	p.Pinned = true
	secret := strings.TrimSpace(s.APITokenSecret)
	if secret == "" && !s.APITokenClear && s.APITokenID == storedID {
		secret = stored
	}
	if s.APITokenClear || s.APITokenID == "" || secret == "" {
		p.Problem = "The certificate is trusted, but no token is set yet, so only the certificate was checked."
		return p, nil
	}
	p.TokenChecked = true
	if !uuidLike(secret) || strings.HasPrefix(secret, "00000000") || f.opts.API == "rejected" {
		p.Problem = "The Proxmox API rejected the token " + s.APITokenID + ": it is wrong, was deleted, or has expired. Check the token ID and paste the secret again, or create a new token."
		return p, nil
	}
	p.TokenOK = true
	return p, nil
}
func (f *Fake) Connect(ctx context.Context, node string) error {
	f.record("Connect " + node)
	f.mu.Lock()
	fe := f.fe
	f.mu.Unlock()
	if node == "" {
		node = "pve1"
	}
	var c *exec.Cmd
	if f.opts.TerminalCommand != nil {
		c = f.opts.TerminalCommand(node)
	} else {
		c = exec.Command("sh", "-c", `printf 'root@%s.example.invalid password (this is the demo: type anything and press enter): ' "$0"; stty -echo 2>/dev/null; read -r _; stty echo 2>/dev/null; echo`, node)
	}
	if fe == nil {
		return errors.New("no frontend attached")
	}
	if err := fe.RunInTerminal(c, "ssh will now log in to "+node+" as root. If it asks for a password, that is root's password on "+node+", typed into ssh itself: nixlxc never sees or stores it. To stop being asked, add your SSH public key to /root/.ssh/authorized_keys on one Proxmox node (the cluster shares that file)."); err != nil {
		return err
	}
	f.mu.Lock()
	f.loggedIn[node] = true
	if node == "pve1" {
		f.entryLoggedIn = true
	}
	f.mu.Unlock()
	return nil
}

// hostSettings: the config file's settings. deployed: what the containers
// were last updated to.
func (f *Fake) hostSettings(host string) state.HostSettings {
	f.offMu.Lock()
	defer f.offMu.Unlock()
	if s, ok := f.hostSet[host]; ok {
		return s
	}
	return state.HostSettings{Tailnet: true, TailnetName: host}
}

func (f *Fake) SaveHost(ctx context.Context, host string, s state.HostSettings, push bool) (state.HostSaved, []state.FieldError, error) {
	f.record(fmt.Sprintf("SaveHost %s %+v push=%v", host, s, push))
	if strings.ContainsAny(s.TailnetName, " ._") {
		return state.HostSaved{}, []state.FieldError{{Field: state.FieldTailnetName, Message: "Use lower-case letters, digits and dashes."}}, nil
	}
	if s.TailnetName == "" {
		s.TailnetName = host
	}
	changed := s != f.hostSettings(host)
	f.offMu.Lock()
	f.hostSet[host] = s
	f.offMu.Unlock()
	return state.HostSaved{Changed: changed, Committed: changed, Pushed: push}, nil, nil
}

func (f *Fake) Services(ctx context.Context, host string) (state.HostServices, error) {
	f.record("Services " + host)
	if err := f.pause(ctx, time.Second); err != nil {
		return state.HostServices{}, err
	}
	hs := state.HostServices{Host: host, Recorded: host != "vaultwarden"}
	f.offMu.Lock()
	d, ok := f.deployed[host]
	f.offMu.Unlock()
	if !ok {
		d = state.HostSettings{TailnetName: host}
	}
	hs.TailnetName, hs.WebPort = d.TailnetName, d.WebPort
	add := func(proto string, port int, proc, what string, r state.Reach) {
		hs.Ports = append(hs.Ports, state.OpenPort{Proto: proto, Port: port, Process: proc, Unit: proc + ".service", What: what, Reach: r})
	}
	add("tcp", 22, "sshd", "SSH Daemon", state.ReachEverywhere)
	switch host {
	case "immich":
		add("tcp", 2283, "immich", "Immich server", state.ReachTailnet)
		add("tcp", 5432, "postgres", "PostgreSQL Server", state.ReachInside)
	case "jellyfin":
		add("tcp", 8096, "jellyfin", "Jellyfin Media Server", state.ReachTailnet)
	}
	return hs, nil
}

func (f *Fake) Tailnet(ctx context.Context, host string) (state.TailnetState, error) {
	f.record("Tailnet " + host)
	if err := f.pause(ctx, 700*time.Millisecond+time.Duration(len(host))*90*time.Millisecond); err != nil {
		return state.TailnetState{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if t, ok := f.tail[host]; ok {
		return t, nil
	}
	return state.TailnetState{Host: host, Joined: state.No, State: "NoState"}, nil
}

// --- the NAS ------------------------------------------------------------------

func (f *Fake) NAS(ctx context.Context) (state.NASSnapshot, error) {
	f.record("NAS")
	if err := f.pause(ctx, 1600*time.Millisecond); err != nil {
		return state.NASSnapshot{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	snap := state.NASSnapshot{At: time.Now(), Configured: f.settings.NASServer != "" && f.settings.NASExportBase != "", Server: f.settings.NASServer, Options: f.settings.NFSOptions, Nodes: nodes}
	inv, _ := f.Inventory()
	for _, app := range inv.NASApps {
		_, custom := f.settings.NASPaths[app]
		a := state.NASApp{Name: app, Export: f.export(app), Custom: custom, Exported: f.exported[app]}
		for _, h := range inv.Hosts {
			for _, u := range h.NAS {
				if u.App == app {
					a.UsedBy = append(a.UsedBy, u)
				}
			}
		}
		for _, n := range nodes {
			if !n.Online {
				continue
			}
			if n.Name == "pve2" && !f.loggedIn["pve2"] {
				a.Nodes = append(a.Nodes, state.NASNodeState{Node: n.Name, NeedsLogin: true, Problem: "pve2 asks for root's password, because no SSH key is set up for it."})
				continue
			}
			s := f.nasNode[app][n.Name]
			s.Node = n.Name
			a.Nodes = append(a.Nodes, s)
		}
		snap.Apps = append(snap.Apps, a)
	}
	return snap, nil
}

// --- secrets ------------------------------------------------------------------

// auditData: every item, with the CA's key first when the options ask for it.
func (f *Fake) auditData() []state.ItemAudit {
	if !f.opts.CAKey {
		return standardItems()
	}
	key := state.ItemAudit{Vault: "Homelab", Item: "ca-keys", Service: "ca-keys", Template: "secrets/ca/ca-keys.env", UsedBy: []string{"ca"}, State: state.ItemOK,
		Fields: []state.FieldAudit{{Name: "CA_KEY", What: "The key the internal CA signs with.", GetIt: "nixlxc makes it: the Certs tab, step 2.", FromCertsTab: true, State: state.FieldOK}}}
	if f.opts.TLSDone < 2 {
		key.State, key.Fields[0].State = state.ItemMissing, state.FieldMissing
		key.Issues = []string{"The item does not exist in the Homelab vault. The Certs tab makes it."}
	}
	return append([]state.ItemAudit{key}, standardItems()...)
}

func standardItems() []state.ItemAudit {
	F := func(name, what, get string, gen bool, st state.FieldState) state.FieldAudit {
		return state.FieldAudit{Name: name, What: what, GetIt: get, CanGenerate: gen, State: st}
	}
	return []state.ItemAudit{
		{Vault: "Homelab", Item: "tailscale", Service: "tailscale", Template: "secrets/common/tailscale.env", Common: true, State: state.ItemOK,
			Fields: []state.FieldAudit{F("AUTHKEY", "A reusable pre-authentication key that lets a new container join the tailnet.", "Create one in the Headscale server with: headscale preauthkeys create --reusable --expiration 90d --user homelab", false, state.FieldOK)}},
		{Vault: "Homelab", Item: "restic", Service: "restic", Template: "secrets/common/restic.env", Common: true, State: state.ItemIssues,
			Fields: []state.FieldAudit{F("RESTIC_PASSWORD", "The password that encrypts the backup repository.", "Any long random value. Keep a copy somewhere safe: without it the backups cannot be read.", true, state.FieldPlaceholder)},
			Issues: []string{"RESTIC_PASSWORD still holds the placeholder value. Replace it before relying on the backups."}},
		{Vault: "Homelab", Item: "immich", Service: "immich", Template: "secrets/immich/immich.env", UsedBy: []string{"immich"}, State: state.ItemOK,
			Fields: []state.FieldAudit{
				F("DB_PASSWORD", "The password of immich's PostgreSQL user.", "Any random value; nixlxc can generate one.", true, state.FieldOK),
				F("JWT_SECRET", "The key immich signs login sessions with.", "Any random value; nixlxc can generate one.", true, state.FieldOK),
			}},
		{Vault: "Homelab", Item: "jellyfin", Service: "jellyfin", Template: "secrets/jellyfin/jellyfin.env", UsedBy: []string{"jellyfin"}, State: state.ItemIssues,
			Fields: []state.FieldAudit{F("API_KEY", "The API key other services use to talk to jellyfin.", "In jellyfin: Dashboard, API Keys, then the plus button.", false, state.FieldNotHidden)},
			Issues: []string{"API_KEY is stored in a visible text field. Enter it again so it is stored as a hidden field."}},
		{Vault: "Homelab", Item: "paperless", Service: "paperless", Template: "secrets/paperless/paperless.env", UsedBy: []string{"paperless"}, State: state.ItemMissing,
			Fields: []state.FieldAudit{
				F("SECRET_KEY", "The key paperless signs sessions and tokens with.", "Any random value; nixlxc can generate one.", true, state.FieldMissing),
				F("ADMIN_PASSWORD", "The password of the first paperless administrator.", "Choose one; you log in to paperless with it.", true, state.FieldMissing),
			},
			Issues: []string{"The item does not exist in the Homelab vault. Filling in its fields creates it, which needs a login that can write."}},
		{Vault: "Homelab", Item: "nextcloud", Service: "nextcloud", Template: "secrets/nextcloud/nextcloud.env", UsedBy: []string{"nextcloud"}, State: state.ItemDuplicate,
			DuplicateIDs: []string{"item-0001", "item-0002"},
			Fields:       []state.FieldAudit{F("ADMIN_PASSWORD", "The password of the nextcloud administrator.", "Choose one.", true, state.FieldUnknown)},
			Issues:       []string{"Two items are called nextcloud. Delete the one that is not in use in Proton Pass."}},
		{Vault: "Homelab", Item: "vaultwarden", Service: "vaultwarden", Template: "secrets/vaultwarden/vaultwarden.env", UsedBy: []string{"vaultwarden"}, State: state.ItemIssues,
			Fields: []state.FieldAudit{
				F("ADMIN_TOKEN", "The token that opens vaultwarden's admin page.", "Any long random value; nixlxc can generate one.", true, state.FieldMissing),
				F("SMTP_PASSWORD", "The password of the mail account vaultwarden sends from.", "From your mail provider's app password page.", false, state.FieldOK),
			},
			Stale: []string{"OLD_ADMIN_TOKEN"},
			Notes: []string{"OLD_ADMIN_TOKEN is on the item but no template uses it."}},
		{Vault: "Homelab", Item: "gitea", Service: "gitea", Template: "secrets/gitea/gitea.env", UsedBy: []string{"gitea"}, State: state.ItemIssues,
			Fields: []state.FieldAudit{
				F("SECRET_KEY", "The key gitea encrypts its own secrets with.", "Any random value; nixlxc can generate one.", true, state.FieldPlaceholder),
				F("INTERNAL_TOKEN", "The token gitea's own processes use to talk to each other.", "Any random value; nixlxc can generate one.", true, state.FieldOK),
			}},
	}
}

func (f *Fake) SecretsInventory() ([]state.ItemAudit, error) {
	items := f.auditData()
	for i := range items {
		items[i].State = state.ItemUnchecked
		items[i].Stale, items[i].Issues, items[i].Notes, items[i].DuplicateIDs = nil, nil, nil, nil
		for j := range items[i].Fields {
			items[i].Fields[j].State = state.FieldUnchecked
		}
	}
	return items, nil
}

func (f *Fake) Session() state.Role {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.session
}

func (f *Fake) PassCLILogin() bool { return f.opts.PassCLILogin }

func (f *Fake) TokenHelp(r state.Role) string {
	scope := "read the items in the Homelab vault"
	if r == state.Editor {
		scope = "read, create and change the items in the Homelab vault"
	}
	return "Create a token with the Proton Pass command line tool on a computer where you are logged in:\n\n" +
		"  pass-cli access-token create --vault Homelab --role " + string(r) + " --expires 1h\n\n" +
		"The " + string(r) + " role can " + scope + ", and nothing else. Use the shortest expiry that works for you; one hour is plenty for a session.\n\n" +
		"Copy the token it prints and paste it below. (In this demo any token works, except one containing the word bad.)"
}

// LoginWeb pretends to be pass-cli's browser login.
func (f *Fake) LoginWeb(ctx context.Context) error {
	f.record("LoginWeb")
	c := exec.Command("sh", "-c", `echo "Please open the following URL in your browser to complete authentication:"; echo; echo "https://account.example.invalid/login"; echo; printf "(This is the demo: press enter to go on.) "; read -r _`)
	if err := f.fe.RunInTerminal(c, "Open the link below in your browser and log in."); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.LoginErr; err != nil {
		f.LoginErr = nil
		return err
	}
	f.session = state.Editor
	return nil
}

func (f *Fake) Login(ctx context.Context, role state.Role, token string) error {
	f.record("Login " + string(role))
	if err := f.pause(ctx, 800*time.Millisecond); err != nil {
		return err
	}
	if strings.Contains(token, "bad") {
		return errors.New("the token is not valid or has expired")
	}
	f.mu.Lock()
	f.session = role
	f.mu.Unlock()
	return nil
}

func (f *Fake) Logout() {
	f.record("Logout")
	f.mu.Lock()
	f.session = state.NoRole
	f.mu.Unlock()
}

func (f *Fake) AuditSecrets(ctx context.Context) ([]state.ItemAudit, error) {
	f.record("AuditSecrets")
	if f.Session() == state.NoRole {
		return nil, errors.New("there is no Proton Pass session")
	}
	if err := f.pause(ctx, 1200*time.Millisecond); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]state.ItemAudit, len(f.items))
	for i, it := range f.items {
		c := it
		c.Fields = append([]state.FieldAudit(nil), it.Fields...)
		out[i] = c
	}
	return out, nil
}

// --- plans --------------------------------------------------------------------

func (f *Fake) PlanDeploy(ctx context.Context, hosts []string, node string) (state.Plan, error) {
	f.record(fmt.Sprintf("PlanDeploy %s %s", strings.Join(hosts, ","), node))
	if err := f.pause(ctx, 900*time.Millisecond); err != nil {
		return state.Plan{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	p := state.Plan{
		Title:     "Deploy " + strings.Join(hosts, ", "),
		Summary:   "Creates each container that does not exist yet, configures it from the repo, sends its secrets and joins it to the tailnet. Running it again on a deployed host only brings it up to date.",
		NeedsRole: state.Viewer,
	}
	if node != "" {
		p.Title += " on " + node
	}
	for _, h := range hosts {
		rt := f.cluster[h]
		if rt == nil {
			p.Blockers = append(p.Blockers, h+" is not a host in the repo.")
			continue
		}
		if rt.conflict != "" {
			p.Blockers = append(p.Blockers, rt.conflict+" Remove or rename one of them in Proxmox, then try again.")
			continue
		}
		target := node
		if rt.deployed {
			target = rt.node
		}
		if !rt.deployed {
			p.Steps = append(p.Steps, state.PlanStep{Target: h, Action: "Create the container on " + target, Detail: "A new unprivileged container from the nixos-lxc template."})
		}
		p.Steps = append(p.Steps,
			state.PlanStep{Target: h, Action: "Write the container's configuration", Detail: "Cores, memory and NAS mount points from the repo."},
			state.PlanStep{Target: h, Action: "Send the secrets", Detail: "Rendered from Proton Pass on this machine and copied into the container."},
			state.PlanStep{Target: h, Action: "Rebuild NixOS from the repo"},
			state.PlanStep{Target: h, Action: "Join the tailnet"},
		)
		for _, s := range specs {
			if s.Name != h {
				continue
			}
			for _, u := range s.NAS {
				if f.exported[u.App] == state.No {
					p.Warnings = append(p.Warnings, "The NAS does not export "+f.export(u.App)+", which "+h+" mounts. The container starts, but "+u.Path+" stays empty until the export exists.")
				}
			}
		}
		if h == "paperless" {
			p.Warnings = append(p.Warnings, "The paperless item does not exist in Proton Pass, so its secrets cannot be sent. Fill it in on the Secrets tab first, or the deploy stops at that step.")
		}
		if rt.deployed && rt.status == "stopped" {
			p.Warnings = append(p.Warnings, h+" is stopped. It is started for the rebuild.")
		}
	}
	if len(p.Blockers) > 0 {
		return p, nil
	}
	hs := append([]string(nil), hosts...)
	p.Run = func(ctx context.Context, pr state.Progress) error {
		for _, h := range hs {
			if err := f.runDeploy(ctx, pr, h, node); err != nil {
				return err
			}
		}
		return nil
	}
	return p, nil
}

func (f *Fake) runDeploy(ctx context.Context, pr state.Progress, h, node string) error {
	f.mu.Lock()
	rt := f.cluster[h]
	deployed := rt.deployed
	fe := f.fe
	f.mu.Unlock()
	if !deployed {
		pr.Step("Create the container for " + h + " on " + node)
		pr.Info("Using VMID 1" + fmt.Sprint(20+len(h)))
		if err := f.pause(ctx, 1500*time.Millisecond); err != nil {
			return err
		}
	}
	pr.Step("Write the configuration of " + h)
	if err := f.pause(ctx, 600*time.Millisecond); err != nil {
		return err
	}
	if h == "paperless" && fe != nil {
		pr.Step("Ask for the console password of " + h)
		ans, err := fe.Ask(ctx, state.Prompt{
			Title:    "Console password for paperless",
			Help:     "The container can have a root password for the Proxmox console, for when the network is down.\nType one, or leave it empty to keep console login disabled.\nIt is set in the container and not stored anywhere else.",
			Hidden:   true,
			Optional: true,
		})
		if err != nil {
			return err
		}
		if ans != "" {
			pr.Info("A console password is set.")
		} else {
			pr.Info("Console login stays disabled.")
		}
	}
	pr.Step("Send the secrets to " + h)
	if err := f.pause(ctx, 700*time.Millisecond); err != nil {
		return err
	}
	if h == "paperless" {
		pr.Warn("The paperless item is missing from Proton Pass; its secrets were skipped.")
	}
	pr.Step("Rebuild NixOS in " + h)
	out := pr.Output()
	for i := 0; i < 140; i++ {
		if err := f.pause(ctx, 30*time.Millisecond); err != nil {
			return err
		}
		fmt.Fprintf(out, "building '/nix/store/%032x-%s-unit-%d.drv'...\n", i*7919+len(h), h, i)
		if i%25 == 0 {
			fmt.Fprintf(out, "copying path '/nix/store/%032x-source' from 'https://cache.example.invalid'...\n", i)
		}
		if h == "gitea" && i == 90 {
			fmt.Fprintln(out, "error: builder for '/nix/store/00000000000000000000000000000000-gitea-config.drv' failed with exit code 1;")
			fmt.Fprintln(out, "       last 2 log lines:")
			fmt.Fprintln(out, "       > gitea: option services.gitea.settings.server.ROOT_URL is not set")
			fmt.Fprintln(out, "       > make: *** [Makefile:12: config] Error 1")
			return errors.New("the rebuild of gitea failed (nixos-rebuild exited with status 1).\nerror: builder for '/nix/store/00000000000000000000000000000000-gitea-config.drv' failed with exit code 1\n> gitea: option services.gitea.settings.server.ROOT_URL is not set")
		}
	}
	fmt.Fprintln(out, "activating the configuration...")
	fmt.Fprintln(out, "setting up /etc...")
	pr.Step("Join " + h + " to the tailnet")
	if err := f.pause(ctx, 900*time.Millisecond); err != nil {
		return err
	}
	f.mu.Lock()
	if !rt.deployed {
		rt.deployed = true
		rt.node = node
		rt.vmid = fmt.Sprint(120 + len(h))
	}
	rt.status = "running"
	for _, s := range specs {
		if s.Name == h {
			for _, u := range s.NAS {
				rt.attached[u.App] = state.Yes
			}
		}
	}
	f.tail[h] = state.TailnetState{Host: h, Joined: state.Yes, State: "Running", Name: h + ".tailnet.example.invalid"}
	f.mu.Unlock()
	pr.Info(h + " joined as " + h + ".tailnet.example.invalid")
	return nil
}

func (f *Fake) PlanRotate(ctx context.Context, host string) (state.Plan, error) {
	f.record("PlanRotate " + host)
	if err := f.pause(ctx, 600*time.Millisecond); err != nil {
		return state.Plan{}, err
	}
	f.mu.Lock()
	rt := f.cluster[host]
	f.mu.Unlock()
	p := state.Plan{
		Title:     "Send the secrets to " + host + " again",
		Summary:   "Renders " + host + "'s secrets from Proton Pass, copies them into the container and restarts the services that read them. Safe to repeat.",
		NeedsRole: state.Viewer,
		Steps: []state.PlanStep{
			{Target: host, Action: "Render the secret files from Proton Pass"},
			{Target: host, Action: "Replace the secret files in the container", Detail: "The old files are overwritten. Their values are still in Proton Pass unless you changed them there."},
			{Target: host, Action: "Restart " + host + " and tailscale"},
		},
	}
	if rt != nil && rt.status == "stopped" {
		p.Blockers = append(p.Blockers, host+" is stopped, so nothing can be copied into it. Start the container in Proxmox, or deploy it again, first.")
		return p, nil
	}
	p.Run = func(ctx context.Context, pr state.Progress) error {
		for _, s := range []string{"Render the secret files", "Copy them into " + host, "Restart the services"} {
			pr.Step(s)
			if err := f.pause(ctx, 900*time.Millisecond); err != nil {
				return err
			}
		}
		pr.Info("2 services restarted.")
		return nil
	}
	return p, nil
}

func (f *Fake) PlanUpdate(ctx context.Context, host string) (state.Plan, error) {
	f.record("PlanUpdate " + host)
	return state.Plan{
		Title:   "Update " + host,
		Summary: "Switches the container to the configuration in this repo.",
		Steps:   []state.PlanStep{{Target: host, Action: "nixos-rebuild switch"}},
		Run: func(ctx context.Context, pr state.Progress) error {
			pr.Step("Rebuild NixOS in " + host)
			if err := f.pause(ctx, time.Second); err != nil {
				return err
			}
			s := f.hostSettings(host)
			f.offMu.Lock()
			f.deployed[host] = s
			f.offMu.Unlock()
			return nil
		},
	}, nil
}

func (f *Fake) PlanJoin(ctx context.Context, host string, force bool) (state.Plan, error) {
	f.record(fmt.Sprintf("PlanJoin %s %v", host, force))
	if err := f.pause(ctx, 600*time.Millisecond); err != nil {
		return state.Plan{}, err
	}
	p := state.Plan{
		Title:     "Join " + host + " to the tailnet",
		Summary:   "Reads the pre-authentication key from Proton Pass and runs tailscale up in the container.",
		NeedsRole: state.Viewer,
	}
	if force {
		p.Title = "Join " + host + " to the tailnet again"
		p.Steps = append(p.Steps, state.PlanStep{Target: host, Action: "Log out of the tailnet and discard the node key", Detail: "The tailnet forgets this machine; it gets a new key and possibly a new address.", Destructive: true})
		p.Warnings = append(p.Warnings, "Other machines that reach "+host+" by its tailnet address may need the new one.")
	}
	p.Steps = append(p.Steps, state.PlanStep{Target: host, Action: "Run tailscale up with the pre-authentication key"})
	p.Run = func(ctx context.Context, pr state.Progress) error {
		if force {
			pr.Step("Log out of the tailnet")
			if err := f.pause(ctx, 800*time.Millisecond); err != nil {
				return err
			}
		}
		pr.Step("Join the tailnet")
		if err := f.pause(ctx, 1200*time.Millisecond); err != nil {
			return err
		}
		f.mu.Lock()
		f.tail[host] = state.TailnetState{Host: host, Joined: state.Yes, State: "Running", Name: host + ".tailnet.example.invalid"}
		f.mu.Unlock()
		pr.Info("Joined as " + host + ".tailnet.example.invalid")
		return nil
	}
	return p, nil
}

func (f *Fake) PlanNAS(ctx context.Context, apps []string) (state.Plan, error) {
	f.record("PlanNAS " + strings.Join(apps, ","))
	if err := f.pause(ctx, 1100*time.Millisecond); err != nil {
		return state.Plan{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(apps) == 0 {
		inv, _ := f.Inventory()
		apps = inv.NASApps
	}
	p := state.Plan{
		Title:   "Install or repair the NAS mounts",
		Summary: "Writes a mount unit for each data source on every online node, mounts it, and creates the .nas marker where it is missing. Safe to repeat: what is already right is left alone.",
	}
	if len(apps) == 1 {
		p.Title = "Install or repair the NAS mount for " + apps[0]
	}
	p.Warnings = append(p.Warnings, "pve3 is offline and is skipped. Run this again once it is back.")
	if !f.loggedIn["pve2"] {
		p.Warnings = append(p.Warnings, "pve2 needs a login, so it is skipped. Press c on the NAS tab to log in, then plan again.")
	}
	type fix struct{ app, node string }
	var fixes []fix
	for _, app := range apps {
		if f.exported[app] == state.No {
			p.Warnings = append(p.Warnings, "The NAS does not export "+f.export(app)+", so "+app+" is skipped. Create the dataset and its NFS share on the NAS first.")
			continue
		}
		for _, n := range []string{"pve1", "pve2"} {
			if n == "pve2" && !f.loggedIn["pve2"] {
				continue
			}
			s := f.nasNode[app][n]
			switch {
			case s.Unit == state.UnitMissing:
				p.Steps = append(p.Steps, state.PlanStep{Target: n, Action: "Install the mount unit for " + app, Detail: "/mnt/nas/" + app + " from " + f.settings.NASServer + ":" + f.export(app)})
			case s.Unit == state.UnitStale:
				p.Steps = append(p.Steps, state.PlanStep{Target: n, Action: "Rewrite the mount unit for " + app + " and remount it", Detail: "Containers using it lose access for a moment."})
			case !s.Mounted:
				p.Steps = append(p.Steps, state.PlanStep{Target: n, Action: "Mount " + app})
			case !s.SourceMatches:
				p.Steps = append(p.Steps, state.PlanStep{Target: n, Action: "Unmount " + s.Source + " and mount " + f.export(app) + " instead", Detail: "Files written to the old mount stay on the NAS, at the old path."})
			case s.Marker != state.Yes:
				p.Steps = append(p.Steps, state.PlanStep{Target: n, Action: "Create the .nas marker for " + app})
			default:
				continue
			}
			fixes = append(fixes, fix{app, n})
		}
	}
	if len(fixes) == 0 {
		return p, nil
	}
	p.Run = func(ctx context.Context, pr state.Progress) error {
		for _, fx := range fixes {
			pr.Step(fx.node + ": " + fx.app)
			fmt.Fprintf(pr.Output(), "[%s] systemctl daemon-reload\n[%s] systemctl restart mnt-nas-%s.mount\n", fx.node, fx.node, fx.app)
			if err := f.pause(ctx, 700*time.Millisecond); err != nil {
				return err
			}
			f.mu.Lock()
			f.nasNode[fx.app][fx.node] = state.NASNodeState{Checked: true, Unit: state.UnitCurrent, Mounted: true, Source: f.settings.NASServer + ":" + f.export(fx.app), SourceMatches: true, Marker: state.Yes}
			f.mu.Unlock()
		}
		return nil
	}
	return p, nil
}

func (f *Fake) SaveSecret(ctx context.Context, w state.SecretWrite) (state.ItemAudit, error) {
	var names []string
	for n := range w.Fields {
		names = append(names, n)
	}
	sort.Strings(names)
	f.record("SaveSecret " + w.Item + " " + strings.Join(names, ","))
	if f.Session() != state.Editor {
		return state.ItemAudit{}, errors.New("this login cannot write")
	}
	if err := f.pause(ctx, 2*time.Second); err != nil {
		return state.ItemAudit{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.SaveErr; err != nil {
		f.SaveErr = nil
		return state.ItemAudit{}, err
	}
	for i := range f.items {
		x := &f.items[i]
		if x.Vault != w.Vault || x.Item != w.Item {
			continue
		}
		x.State, x.Issues, x.Stale = state.ItemOK, nil, nil
		x.Fields = append([]state.FieldAudit(nil), x.Fields...)
		for j := range x.Fields {
			if _, ok := w.Fields[x.Fields[j].Name]; ok || x.Fields[j].State == state.FieldNotHidden {
				x.Fields[j].State = state.FieldOK
			}
			if x.Fields[j].State == state.FieldMissing {
				x.State = state.ItemIssues
			}
		}
		return *x, nil
	}
	return state.ItemAudit{}, fmt.Errorf("there is no item %s in %s", w.Item, w.Vault)
}

// CallLog returns the backend calls made so far, for tests.
func (f *Fake) CallLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.Calls...)
}
