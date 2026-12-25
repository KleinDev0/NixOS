package tui

import (
	"fmt"
	"sort"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"github.com/KleinDev0/NixOS/cli/state"
)

// setField is one row of the settings form. Every field can carry several
// lines of help (shown beside or under the form while it is selected) and
// can be secret: a secret field is edited with a masked input and its value
// is never drawn.
type setField struct {
	key     string // the FieldError.Field it answers to
	label   string
	help    string
	section string // "" for the general settings
	// helpFn, when set, adds help that comes from the backend (the API
	// token instructions) below help.
	helpFn func(*model) string
	secret bool
	app    string // for a custom NAS path
	stale  string // the setting key of a custom path for an app no host uses
	get    func(*state.Settings) string
	set    func(*state.Settings, string)
	def    func(*state.Settings) string // shown when the value is empty
	// show and status, when set, replace how the value and its state are
	// drawn (for the API token secret, whose stored value is never known
	// here).
	show   func(*model, *state.Settings) string
	status func(*model, *state.Settings) cell
	api    bool // part of the Proxmox API settings
}

const (
	secNASPaths = "Custom NAS export paths"
	secAPI      = "Proxmox API (optional)"
)

// baseFields are the fixed settings. To add one, append a setField here
// with its help text (and secret: true for a credential), add the value to
// state.Settings, and the form, the masked editor, the help pane and the
// validation messages all pick it up.
var baseFields = []setField{
	{
		key:   state.FieldPVEHost,
		label: "Proxmox entry node",
		help: "The Proxmox node nixlxc connects to first, as root over SSH. Any node of the cluster works: nixlxc finds the others from it.\n\n" +
			"Use its address, or a name your SSH configuration knows. For example: pve1.example.invalid or 192.0.2.10.\n\n" +
			"No SSH key is needed: without one, ssh asks for root's password on that node when nixlxc first connects, and nixlxc never sees it. To stop being asked, add your SSH public key to /root/.ssh/authorized_keys on one node; the cluster shares that file with the others.",
		get: func(s *state.Settings) string { return s.PVEHost },
		set: func(s *state.Settings, v string) { s.PVEHost = v },
	},
	{
		key:   state.FieldNASServer,
		label: "NAS address",
		help: "The NAS that serves the NFS exports. Every Proxmox node mounts the exports from it. Only needed when a host stores data on the NAS.\n\n" +
			"Use its LAN address or local name, without http://. For example: nas.example.invalid or 192.0.2.20.",
		get: func(s *state.Settings) string { return s.NASServer },
		set: func(s *state.Settings, v string) { s.NASServer = v },
	},
	{
		key:   state.FieldNASExportBase,
		label: "NAS export base path",
		help: "The directory on the NAS under which every data source has its own export. A data source called photos is expected at this path followed by /photos, unless it has a custom path below.\n\n" +
			"For example: /mnt/tank/apps.",
		get: func(s *state.Settings) string { return s.NASExportBase },
		set: func(s *state.Settings, v string) { s.NASExportBase = v },
	},
	{
		key:   state.FieldNFSOptions,
		label: "NFS mount options",
		help:  "The options the nodes mount the NFS exports with, written as for mount -o. Leave it empty to use nixlxc's defaults.",
		get:   func(s *state.Settings) string { return s.NFSOptions },
		set:   func(s *state.Settings, v string) { s.NFSOptions = v },
		def:   func(*state.Settings) string { return "nixlxc's defaults" },
	},
}

// apiHelp: the backend's instructions for the API token, in full.
func apiHelp(m *model) string {
	if ab := m.apiBackend(); ab != nil {
		return ab.APITokenHelp()
	}
	return ""
}

const apiKeysHelp = "Press t to test the connection with the values on this screen, saved or not, and h to read the instructions below in a larger window."

// apiFields are shown only when the backend implements state.APIBackend.
var apiFields = []setField{
	{
		key:     state.FieldAPIURL,
		label:   "API address",
		section: secAPI,
		api:     true,
		help: "Where the Proxmox API answers: https:// with a node's name or address, and the port if it isn't 8006. Leave it empty to use the entry node on port 8006.\n\n" +
			"With an API token set, the Hosts tab reads the cluster through this address with the token, instead of logging in as root over SSH. Everything that changes something still uses SSH.\n\n" + apiKeysHelp,
		helpFn: apiHelp,
		get:    func(s *state.Settings) string { return s.APIURL },
		set:    func(s *state.Settings, v string) { s.APIURL = v },
		def: func(s *state.Settings) string {
			if s.APIURLDefault != "" {
				return s.APIURLDefault
			}
			return "the entry node, port 8006"
		},
	},
	{
		key:     state.FieldAPITokenID,
		label:   "API token ID",
		section: secAPI,
		api:     true,
		help: "The full ID of a read-only Proxmox API token, user@realm!name, for example nixlxc@pve!dashboard. It is not secret.\n\n" +
			"The token needs only the VM.Audit privilege on /vms. The instructions below create exactly that.\n\n" + apiKeysHelp,
		helpFn: apiHelp,
		get:    func(s *state.Settings) string { return s.APITokenID },
		set: func(s *state.Settings, v string) {
			s.APITokenID = v
			if v != "" {
				s.APITokenClear = false
			}
		},
	},
	{
		key:     state.FieldAPITokenSecret,
		label:   "API token secret",
		section: secAPI,
		api:     true,
		secret:  true,
		help: "The token's secret, the value Proxmox shows once when the token is created (a UUID). It is typed hidden, never shown, and kept only in your settings file. Leave it alone to keep the stored one; press x to remove the token.\n\n" +
			"Proxmox cannot show the secret again. If it is lost, create a new token as described below.\n\n" + apiKeysHelp,
		helpFn: apiHelp,
		get:    func(s *state.Settings) string { return s.APITokenSecret },
		set: func(s *state.Settings, v string) {
			s.APITokenSecret = v
			if v != "" {
				s.APITokenClear = false
			}
		},
		show: func(m *model, s *state.Settings) string {
			th := m.th
			switch {
			case s.APITokenSecret != "":
				return "new secret typed " + th.dim.Render("(hidden)")
			case s.APITokenClear:
				return th.dim.Render("removed when you save")
			case m.settings.APITokenSet:
				return "set " + th.dim.Render("(hidden)")
			}
			return th.dim.Render("not set")
		},
		status: func(m *model, s *state.Settings) cell {
			switch {
			case s.APITokenSecret != "":
				return cell{lvWarn, "not saved yet"}
			case s.APITokenClear:
				return cell{lvWarn, "not saved yet"}
			case m.settings.APITokenSet:
				return cell{lvGood, "saved"}
			}
			return cell{lvUnknown, "not set"}
		},
	},
	{
		key:     state.FieldAPIFingerprint,
		label:   "Certificate fingerprint",
		section: secAPI,
		api:     true,
		help: "The SHA-256 fingerprint of the API's TLS certificate, AA:BB:..., pinned so that nixlxc accepts exactly that certificate. Proxmox uses a self-signed certificate by default, so this is normally needed.\n\n" +
			"The easiest way to fill it in: press t to test the connection, compare the fingerprint the server presents with the node's own, and press p to pin it if they match. Leave it empty only when the node has a certificate from an authority this machine trusts.\n\n" + apiKeysHelp,
		helpFn: apiHelp,
		get:    func(s *state.Settings) string { return s.APIFingerprint },
		set:    func(s *state.Settings, v string) { s.APIFingerprint = v },
		def:    func(*state.Settings) string { return "none" },
		show: func(m *model, s *state.Settings) string {
			if s.APIFingerprint == "" {
				return m.th.dim.Render("none")
			}
			return s.APIFingerprint
		},
		status: func(m *model, s *state.Settings) cell {
			switch {
			case s.APIFingerprint != m.settings.APIFingerprint:
				return cell{lvWarn, "not saved yet"}
			case s.APIFingerprint == "":
				return cell{lvUnknown, "not pinned"}
			case !m.settings.Exists:
				return cell{lvUnknown, "not saved yet"}
			}
			return cell{lvGood, "pinned"}
		},
	},
}

func appField(app string) setField {
	return setField{
		key:     state.FieldNASPathPrefix + app,
		label:   app,
		app:     app,
		section: secNASPaths,
		get:     func(s *state.Settings) string { return s.NASPaths[app] },
		set: func(s *state.Settings, v string) {
			if s.NASPaths == nil {
				s.NASPaths = map[string]string{}
			}
			if v == "" {
				delete(s.NASPaths, app)
			} else {
				s.NASPaths[app] = v
			}
		},
		def: func(s *state.Settings) string {
			if strings.TrimSpace(s.NASExportBase) == "" {
				return "the base path followed by /" + app
			}
			return strings.TrimRight(s.NASExportBase, "/") + "/" + app
		},
		help: "The export on the NAS that " + app + " is mounted from. Leave it empty to use the default, the base path followed by /" + app + ". Set it when the dataset lives somewhere else on the NAS.",
	}
}

// staleField: a custom path in the settings file for an app no host uses
// any more. Its value is not shown (the backend only names it); the row
// can only be removed.
func staleField(key string) setField {
	return setField{
		key:     key,
		label:   key,
		stale:   key,
		section: secNASPaths,
		help:    "Your settings file has a custom export path under " + key + ", but no host in the repo uses a data source by that name any more. It does no harm and is kept until you remove it: press d, then s to save.",
		get: func(s *state.Settings) string {
			if contains(s.StaleOverrides, key) {
				return key
			}
			return ""
		},
		set: func(s *state.Settings, v string) {
			out := s.StaleOverrides[:0:0]
			for _, k := range s.StaleOverrides {
				if k != key {
					out = append(out, k)
				}
			}
			if v != "" {
				out = append(out, key)
			}
			s.StaleOverrides = out
		},
		show: func(m *model, s *state.Settings) string {
			if contains(s.StaleOverrides, key) {
				return "kept " + m.th.dim.Render("(no host uses it)")
			}
			return m.th.dim.Render("removed when you save")
		},
		status: func(m *model, s *state.Settings) cell {
			if !contains(s.StaleOverrides, key) {
				return cell{lvWarn, "not saved yet"}
			}
			return cell{lvWarn, "no host uses it"}
		},
	}
}

type settingsTab struct {
	draft   state.Settings
	dirty   bool
	cur     int
	off     int
	detail  int
	editing bool
	ti      textinput.Model
	si      lineInput
	errs    map[string]string
	saving  bool
}

func (t *settingsTab) reset(m *model) {
	t.draft = cloneSettings(m.settings)
	t.dirty = false
	t.editing = false
	t.si.wipe()
}

// apiBackend: the backend's Proxmox API side, or nil when it has none.
func (m *model) apiBackend() state.APIBackend {
	ab, _ := m.b.(state.APIBackend)
	return ab
}

func (t *settingsTab) fields(m *model) []setField {
	fs := append([]setField(nil), baseFields...)
	for _, a := range m.inv.NASApps {
		fs = append(fs, appField(a))
	}
	// Custom paths for apps nobody uses: the saved ones, so a removed one
	// still shows until it is saved.
	stale := append([]string(nil), m.settings.StaleOverrides...)
	for _, k := range t.draft.StaleOverrides {
		if !contains(stale, k) {
			stale = append(stale, k)
		}
	}
	sort.Strings(stale)
	for _, k := range stale {
		fs = append(fs, staleField(k))
	}
	if m.apiBackend() != nil {
		fs = append(fs, apiFields...)
	}
	return fs
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

func (t *settingsTab) savedValue(m *model, f setField) string {
	s := m.settings
	return f.get(&s)
}

func (t *settingsTab) view(m *model, w, h int) []string {
	th := m.th
	var out []string
	if m.setErr != nil {
		out = append(out, wrapIndent(th.glyph(lvBad, 0)+" ", th.bad.Render("The settings file could not be read: "+errText(m.setErr)), w)...)
	}
	if m.setErr == nil && !m.settings.Exists {
		out = append(out, wrapLines("Welcome. Before nixlxc can reach your Proxmox cluster and your NAS, it needs a few settings for this machine. They are saved in "+m.settings.Path+", never in the repository.", w)...)
		out = append(out, wrapLines("Fill in the entry node and the NAS: select a setting and press enter to change it, then press s to save.", w)...)
	} else if m.setErr == nil {
		out = append(out, th.trunc(th.dim.Render("Saved in ")+m.settings.Path, w))
	}
	out = append(out, t.connectionLines(m, w)...)
	out = append(out, "")

	fields := t.fields(m)
	if t.cur >= len(fields) {
		t.cur = len(fields) - 1
	}
	cols := []column{
		{title: "Setting", min: 10, max: 26, flex: true},
		{title: "Value", min: 12, max: 48, flex: true},
		{title: "State", min: 10, max: 22, flex: true},
	}
	var rows [][]string
	section := ""
	var rowFields []int
	for i, f := range fields {
		if f.section != section && f.section != "" {
			note := ""
			switch f.section {
			case secNASPaths:
				note = "empty means the default path"
			case secAPI:
				note = "for reading the cluster without SSH"
			}
			rows = append(rows, []string{th.bold.Render(f.section), th.dim.Render(note), ""})
			rowFields = append(rowFields, -1)
		}
		section = f.section
		label := f.label
		if i == t.cur {
			label = th.sel.Render(label)
		}
		if f.section != "" {
			label = "  " + label
		}
		val := f.get(&t.draft)
		var vs string
		switch {
		case t.editing && i == t.cur && f.secret:
			vs = t.si.view(th, true, 40)
		case t.editing && i == t.cur:
			vs = t.ti.View()
		case f.show != nil:
			vs = f.show(m, &t.draft)
		case f.secret && val != "":
			vs = "set " + th.dim.Render("(hidden)")
		case val == "" && f.def != nil:
			vs = th.dim.Render("default: " + f.def(&t.draft))
		case val == "":
			vs = th.dim.Render("not set")
		default:
			vs = val
		}
		st := m.cellStr(t.fieldState(m, f))
		if t.editing && i == t.cur {
			st = th.accent.Render("being changed")
		}
		rows = append(rows, []string{label, vs, st})
		rowFields = append(rowFields, i)
	}
	cursorRow := 0
	for r, fi := range rowFields {
		if fi == t.cur {
			cursorRow = r
		}
	}
	var f setField
	if t.cur >= 0 && t.cur < len(fields) {
		f = fields[t.cur]
	}
	return m.master(out, cols, rows, cursorRow, &t.off, func(dw int) []string { return t.detailLines(m, f, dw) }, &t.detail, w, h)
}

func (t *settingsTab) fieldState(m *model, f setField) cell {
	if e, ok := t.errs[f.key]; ok && e != "" {
		return cell{lvBad, "not valid"}
	}
	if f.status != nil {
		return f.status(m, &t.draft)
	}
	if f.get(&t.draft) != t.savedValue(m, f) {
		return cell{lvWarn, "not saved yet"}
	}
	if !m.settings.Exists {
		return cell{lvUnknown, "not saved yet"}
	}
	if f.get(&t.draft) == "" {
		switch {
		case f.def != nil:
			return cell{lvGood, "default"}
		case f.api:
			return cell{lvUnknown, "not set"}
		}
		return cell{lvBad, "empty"}
	}
	return cell{lvGood, "saved"}
}

func (t *settingsTab) connectionLines(m *model, w int) []string {
	th := m.th
	if !m.configured() {
		return nil
	}
	lw := 9
	var l []string
	var pc string
	via := "over SSH through "
	if m.clusterTransport == state.TransportAPI {
		via = "through the Proxmox API at "
	}
	switch {
	case m.clusterSrc.loading && !m.clusterSrc.have:
		pc = th.mark(lvBusy, "connecting", m.frame)
	case m.clusterSrc.login != nil:
		pc = th.mark(lvWarn, m.clusterSrc.login.Reason+" Press c to log in.", 0)
	case m.clusterSrc.err != nil && m.clusterTransport == state.TransportAPI:
		pc = th.mark(lvBad, "the cluster could not be read through the API. The Hosts tab says why; press t on an API setting to test it.", 0)
	case m.clusterSrc.err != nil:
		pc = th.mark(lvBad, "could not connect: "+errText(m.clusterSrc.err), 0)
	case m.clusterSrc.have:
		off := 0
		for _, n := range m.cluster.Nodes {
			if !n.Online {
				off++
			}
		}
		where := m.cluster.EntryNode
		if m.clusterTransport == state.TransportAPI {
			where = m.settings.APIURL
			if where == "" {
				where = m.settings.APIURLDefault
			}
		}
		s := fmt.Sprintf("connected %s%s; %d %s", via, where, len(m.cluster.Nodes), plural(len(m.cluster.Nodes), "node", "nodes"))
		l := lvGood
		if off > 0 {
			s += fmt.Sprintf(", %d offline", off)
			l = lvWarn
		}
		pc = th.mark(l, s, 0)
	default:
		pc = th.mark(lvUnknown, "not checked", 0)
	}
	l = append(l, th.trunc(th.fit(th.dim.Render("Proxmox"), lw)+pc, w))
	var nc string
	switch {
	case m.nasSrc.loading && !m.nasSrc.have:
		nc = th.mark(lvBusy, "checking", m.frame)
	case m.nasSrc.login != nil:
		nc = th.mark(lvWarn, "not checked, because the entry node needs a login. Press c to log in.", 0)
	case m.nasSrc.err != nil:
		nc = th.mark(lvBad, "could not check: "+errText(m.nasSrc.err), 0)
	case m.nasSrc.have && !m.nas.Configured:
		nc = th.mark(lvWarn, "no NAS address or base path set", 0)
	case m.nasSrc.have && m.nas.ExportsNote != "":
		nc = th.mark(lvWarn, m.nas.Server+": "+m.nas.ExportsNote, 0)
	case m.nasSrc.have:
		nc = th.mark(lvGood, m.nas.Server+" lists its exports", 0)
	default:
		nc = th.mark(lvUnknown, "not checked", 0)
	}
	l = append(l, th.trunc(th.fit(th.dim.Render("NAS"), lw)+nc, w))
	return l
}

func (t *settingsTab) detailLines(m *model, f setField, w int) []string {
	th := m.th
	if f.get == nil {
		return nil
	}
	var l []string
	l = append(l, th.title.Render(f.label))
	if e := t.errs[f.key]; e != "" {
		l = append(l, wrapIndent(th.glyph(lvBad, 0)+" ", th.bad.Render(e), w)...)
	}
	saved := t.savedValue(m, f)
	if cur := f.get(&t.draft); cur != saved && !f.secret && f.stale == "" {
		sv := saved
		if sv == "" {
			sv = "empty"
		}
		l = append(l, wrapIndent(th.dim.Render("Saved value: "), sv, w)...)
	}
	l = append(l, "")
	l = append(l, wrapLines(f.help, w)...)
	if f.helpFn != nil {
		if more := f.helpFn(m); more != "" {
			l = append(l, "", th.hline(min(w, 40)), "")
			l = append(l, wrapHelp(more, w)...)
		}
	}
	return l
}

func (t *settingsTab) onAPI(m *model) bool {
	fs := t.fields(m)
	return t.cur < len(fs) && fs[t.cur].api
}

// tokenStored: a token is saved, or one is being entered.
func (t *settingsTab) tokenStored(m *model) bool {
	if t.draft.APITokenClear {
		return false
	}
	return m.settings.APITokenSet || t.draft.APITokenID != "" || t.draft.APITokenSecret != ""
}

func (t *settingsTab) hints(m *model) []hint {
	if t.editing {
		return []hint{{"enter", "keep this value"}, {"esc", "cancel the edit"}}
	}
	hs := []hint{{m.th.arrows(), "move"}, {"enter", "change"}}
	if t.dirty || !m.settings.Exists {
		hs = append(hs, hint{"s", "save"})
	}
	if t.dirty {
		hs = append(hs, hint{"u", "undo the changes"})
	}
	fs := t.fields(m)
	if t.cur < len(fs) {
		f := fs[t.cur]
		if (f.app != "" && f.get(&t.draft) != "") || (f.stale != "" && f.get(&t.draft) != "") {
			hs = append(hs, hint{"d", "use the default"})
		}
		if f.api {
			hs = append(hs, hint{"t", "test the connection"}, hint{"h", "token instructions"})
			if t.tokenStored(m) {
				hs = append(hs, hint{"x", "remove the token"})
			}
		}
	}
	if m.clusterSrc.login != nil {
		hs = append(hs, hint{"c", "log in to " + nodeLabel(m.clusterSrc.login.Node)})
	}
	if m.configured() {
		hs = append(hs, hint{"r", "check the connection"})
	}
	return hs
}

func (t *settingsTab) key(m *model, k tea.KeyPressMsg) tea.Cmd {
	fields := t.fields(m)
	switch k.String() {
	case "up":
		if t.cur > 0 {
			t.cur--
			t.detail = 0
		}
		return nil
	case "down":
		if t.cur < len(fields)-1 {
			t.cur++
			t.detail = 0
		}
		return nil
	case "home":
		t.cur, t.detail = 0, 0
		return nil
	case "end":
		t.cur, t.detail = max(0, len(fields)-1), 0
		return nil
	case "pgdown":
		t.detail += 5
		return nil
	case "pgup":
		t.detail = max(0, t.detail-5)
		return nil
	case "r":
		return m.refreshAll(!t.dirty)
	case "c":
		if m.clusterSrc.login != nil {
			return m.connect(m.clusterSrc.login.Node)
		}
		if m.nasSrc.login != nil {
			return m.connect(m.nasSrc.login.Node)
		}
		return nil
	case "u":
		if t.dirty {
			t.reset(m)
			t.errs = nil
			m.setFlash(lvUnknown, "Changes undone. The saved settings are shown again.")
		}
		return nil
	case "s":
		if !t.dirty && m.settings.Exists {
			m.setFlash(lvUnknown, "There are no changes to save.")
			return nil
		}
		if t.saving {
			return nil
		}
		t.saving = true
		m.setFlash(lvBusy, "Saving the settings.")
		return m.saveSettings(cloneSettings(t.draft), "settings")
	case "d", "delete":
		if t.cur < len(fields) && (fields[t.cur].app != "" || fields[t.cur].stale != "") {
			f := fields[t.cur]
			f.set(&t.draft, "")
			t.markDirty(m)
			if t.dirty {
				m.setFlash(lvWarn, "Changed but not saved. Press s to save the settings, or u to undo.")
			}
		}
		return nil
	case "t":
		if ab := m.apiBackend(); ab != nil && t.onAPI(m) {
			pm := &apiProbeModal{ab: ab}
			m.pushModal(pm)
			return pm.start(m)
		}
		return nil
	case "h":
		if t.onAPI(m) {
			m.pushModal(&messageModal{title: "How to create the Proxmox API token", plain: true, text: apiHelp(m)})
		}
		return nil
	case "x":
		if !t.onAPI(m) || !t.tokenStored(m) {
			return nil
		}
		m.pushModal(&confirmModal{
			title: "Remove the API token?",
			text:  "The token ID and its secret are removed from your settings when you save, and the Hosts tab reads the cluster over SSH again. The token itself still exists in Proxmox: delete it there too if nothing else uses it (Datacenter, Permissions, API Tokens).",
			yes:   "remove it (then press s to save)",
			no:    "keep it",
			onYes: func(m *model) tea.Cmd {
				t := &m.setTab
				t.draft.APITokenClear = true
				t.draft.APITokenID = ""
				t.draft.APITokenSecret = ""
				t.markDirty(m)
				m.setFlash(lvWarn, "The token is removed when you save. Press s to save, or u to undo.")
				return nil
			},
		})
		return nil
	case "enter", "e":
		if t.cur >= len(fields) {
			return nil
		}
		f := fields[t.cur]
		if f.stale != "" {
			m.setFlash(lvUnknown, "This custom path is for an app no host uses, so it can only be removed: press d, then s.")
			return nil
		}
		t.editing = true
		if f.secret {
			// Never pre-filled: the stored secret is not known here.
			t.si = lineInput{masked: true}
			return nil
		}
		t.ti = textinput.New()
		t.ti.Prompt = ""
		t.ti.SetWidth(36)
		t.ti.SetValue(f.get(&t.draft))
		t.ti.CursorEnd()
		return t.ti.Focus()
	}
	return nil
}

func (t *settingsTab) markDirty(m *model) {
	t.dirty = false
	for _, f := range t.fields(m) {
		if f.get(&t.draft) != t.savedValue(m, f) {
			t.dirty = true
		}
	}
	if len(t.draft.NASPaths) != len(m.settings.NASPaths) || len(t.draft.StaleOverrides) != len(m.settings.StaleOverrides) {
		t.dirty = true
	}
	if t.draft.APITokenClear || t.draft.APITokenSecret != "" {
		t.dirty = true
	}
}

func (t *settingsTab) editKey(m *model, k tea.KeyPressMsg) tea.Cmd {
	fields := t.fields(m)
	if t.cur >= len(fields) {
		t.editing = false
		return nil
	}
	f := fields[t.cur]
	switch k.String() {
	case "esc", "ctrl+c":
		t.editing = false
		t.si.wipe()
		return nil
	case "enter":
		t.editing = false
		if f.secret {
			if !t.si.empty() {
				f.set(&t.draft, strings.TrimSpace(t.si.value()))
			}
			t.si.wipe()
		} else {
			f.set(&t.draft, strings.TrimSpace(t.ti.Value()))
		}
		delete(t.errs, f.key)
		t.markDirty(m)
		if t.dirty {
			m.setFlash(lvWarn, "Changed but not saved. Press s to save the settings, or u to undo.")
		}
		return nil
	}
	if f.secret {
		t.si.key(k)
		return nil
	}
	var cmd tea.Cmd
	t.ti, cmd = t.ti.Update(k)
	return cmd
}

func (t *settingsTab) passThrough(m *model, msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	t.ti, cmd = t.ti.Update(msg)
	return cmd
}

func (t *settingsTab) paste(m *model, s string) tea.Cmd {
	if !t.editing {
		return nil
	}
	fields := t.fields(m)
	if t.cur < len(fields) && fields[t.cur].secret {
		t.si.paste(s)
		return nil
	}
	var cmd tea.Cmd
	t.ti, cmd = t.ti.Update(tea.PasteMsg{Content: s})
	return cmd
}

func (t *settingsTab) onSaved(m *model, r saveDoneMsg) tea.Cmd {
	if r.tag != "settings" {
		return nil
	}
	t.saving = false
	if r.err != nil {
		m.setFlash(lvBad, "Saving failed: "+errText(r.err))
		return nil
	}
	if len(r.errs) > 0 {
		t.errs = map[string]string{}
		for _, e := range r.errs {
			t.errs[e.Field] = e.Message
		}
		// A secret the backend refused is not kept in the draft: it has
		// to be typed again anyway.
		if _, bad := t.errs[state.FieldAPITokenSecret]; bad {
			t.draft.APITokenSecret = ""
		}
		m.setFlash(lvBad, fmt.Sprintf("Nothing was saved: %d %s not valid. The details say what is expected.", len(r.errs), plural(len(r.errs), "setting is", "settings are")))
		// Jump to the first one.
		for i, f := range t.fields(m) {
			if _, ok := t.errs[f.key]; ok {
				t.cur = i
				t.detail = 0
				break
			}
		}
		return nil
	}
	t.errs = nil
	t.dirty = false
	return m.afterSettingsSaved("Settings saved. Reading the cluster and the NAS with them.")
}

func (m *model) settingsBadge() (string, level, string, string) {
	switch {
	case m.setErr != nil:
		return "Settings", lvBad, "cannot be read", "!"
	case !m.settings.Exists:
		return "Settings", lvWarn, "not set up yet", "!"
	case len(m.setTab.errs) > 0:
		return "Settings", lvBad, "not valid", "!"
	case m.setTab.dirty:
		return "Settings", lvWarn, "not saved", "!"
	}
	stale := len(m.settings.StaleOverrides)
	if stale > 0 {
		return "Settings", lvWarn, fmt.Sprintf("%d unused %s", stale, plural(stale, "path", "paths")), itoa(stale)
	}
	if m.clusterSrc.err != nil && !m.clusterSrc.have && m.clusterSrc.login == nil {
		return "Settings", lvBad, "cannot connect", "!"
	}
	return "Settings", lvGood, "saved", ""
}
