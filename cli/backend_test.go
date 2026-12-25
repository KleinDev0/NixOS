package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/KleinDev0/NixOS/cli/state"
)

var testCfg = &Config{NASServer: "192.0.2.5", NASExportBase: "/mnt/tank/data", NFSOptions: defaultNFSOptions,
	NASPaths: map[string]string{"NAVIDROME": "/mnt/tank/media/music"}}

func probeLine(fields ...string) string { return "app\t" + strings.Join(fields, "\t") }

func TestParseNASProbe(t *testing.T) {
	good := nasProbeHeader + "\n" +
		probeLine("immich", "present", "192.0.2.5:/mnt/tank/data/immich", "nfsvers=4,hard,noatime,_netdev", "1", "nfs4", "192.0.2.5:/mnt/tank/data/immich", "yes") + "\n" +
		probeLine("navidrome", "missing", "", "", "0", "", "", "na") + "\nend\n"
	rows, err := parseNASProbe([]byte(good), []string{"immich", "navidrome"})
	if err != nil {
		t.Fatal(err)
	}
	want := probeRow{App: "immich", Unit: true, What: "192.0.2.5:/mnt/tank/data/immich", Opts: "nfsvers=4,hard,noatime,_netdev",
		Mount: "1", FSType: "nfs4", Source: "192.0.2.5:/mnt/tank/data/immich", Marker: "yes"}
	if rows["immich"] != want {
		t.Errorf("immich: %+v", rows["immich"])
	}
	if r := rows["navidrome"]; r.Unit || r.Mount != "0" || r.Marker != "na" {
		t.Errorf("navidrome: %+v", r)
	}

	ok1 := probeLine("immich", "missing", "", "", "0", "", "", "na")
	for name, bad := range map[string]string{
		"no header":      ok1 + "\nend\n",
		"truncated":      nasProbeHeader + "\n" + ok1 + "\n",
		"missing app":    nasProbeHeader + "\nend\n",
		"extra app":      nasProbeHeader + "\n" + ok1 + "\n" + probeLine("evil", "missing", "", "", "0", "", "", "na") + "\nend\n",
		"duplicate":      nasProbeHeader + "\n" + ok1 + "\n" + ok1 + "\nend\n",
		"bad unit":       nasProbeHeader + "\n" + probeLine("immich", "maybe", "", "", "0", "", "", "na") + "\nend\n",
		"bad mount":      nasProbeHeader + "\n" + probeLine("immich", "missing", "", "", "2", "", "", "na") + "\nend\n",
		"bad marker":     nasProbeHeader + "\n" + probeLine("immich", "missing", "", "", "0", "", "", "si") + "\nend\n",
		"too few fields": nasProbeHeader + "\napp\timmich\tmissing\nend\n",
		"extra field":    nasProbeHeader + "\n" + ok1 + "\tx\nend\n",
		"control char":   nasProbeHeader + "\n" + probeLine("immich", "present", "a\x1b[2Jb", "", "0", "", "", "na") + "\nend\n",
		"overlong":       nasProbeHeader + "\n" + probeLine("immich", "present", strings.Repeat("a", 401), "", "0", "", "", "na") + "\nend\n",
		"garbage line":   nasProbeHeader + "\n" + ok1 + "\nrm -rf /\nend\n",
	} {
		if _, err := parseNASProbe([]byte(bad), []string{"immich"}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestNASNodeState(t *testing.T) {
	e := nasExpectFor(testCfg, "immich")
	if e.What != "192.0.2.5:/mnt/tank/data/immich" || e.Opts != "nfsvers=4,hard,noatime,_netdev" || e.Where != "/mnt/nas/immich" {
		t.Fatalf("expect: %+v", e)
	}
	cur := probeRow{App: "immich", Unit: true, What: e.What, Opts: e.Opts, Mount: "1", FSType: "nfs4", Source: e.What, Marker: "yes"}
	mod := func(f func(*probeRow)) probeRow { r := cur; f(&r); return r }
	cases := []struct {
		name    string
		row     probeRow
		unit    state.UnitState
		mounted bool
		match   bool
		marker  state.Tri
		problem string // substring; "" means no problem
	}{
		{"all good", cur, state.UnitCurrent, true, true, state.Yes, ""},
		{"no unit", probeRow{App: "immich", Mount: "0", Marker: "na"}, state.UnitMissing, false, false, state.Unknown, "There is no mount unit"},
		{"stale what", mod(func(r *probeRow) { r.What = "192.0.2.9:/old" }), state.UnitStale, true, true, state.Yes, "other settings"},
		{"stale opts", mod(func(r *probeRow) { r.Opts = "nfsvers=3,_netdev" }), state.UnitStale, true, true, state.Yes, "other settings"},
		{"not mounted", mod(func(r *probeRow) { r.Mount, r.Marker, r.FSType, r.Source = "0", "na", "", "" }), state.UnitCurrent, false, false, state.Unknown, "is not mounted on pve1"},
		{"wrong source", mod(func(r *probeRow) { r.Source = "192.0.2.9:/other" }), state.UnitCurrent, true, false, state.Yes, "192.0.2.9:/other mounted at /mnt/nas/immich, not 192.0.2.5:/mnt/tank/data/immich"},
		{"not nfs", mod(func(r *probeRow) { r.FSType, r.Source = "ext4", "/dev/sda1" }), state.UnitCurrent, true, false, state.Yes, "ext4 mount, not NFS"},
		{"marker missing", mod(func(r *probeRow) { r.Marker = "no" }), state.UnitCurrent, true, true, state.No, "marker is missing"},
		{"marker hung", mod(func(r *probeRow) { r.Marker = "unknown" }), state.UnitCurrent, true, true, state.Unknown, "couldn't be checked"},
		{"mount hung", mod(func(r *probeRow) { r.Mount, r.Marker = "timeout", "na" }), state.UnitCurrent, false, false, state.Unknown, "didn't answer"},
		{"mounted by hand", mod(func(r *probeRow) { r.Unit = false }), state.UnitMissing, true, true, state.Yes, "won't come back after a reboot"},
	}
	for _, c := range cases {
		s := nasNodeState("pve1", c.row, e)
		if !s.Checked || s.Unit != c.unit || s.Mounted != c.mounted || s.SourceMatches != c.match || s.Marker != c.marker {
			t.Errorf("%s: %+v", c.name, s)
		}
		if (c.problem == "") != (s.Problem == "") || !strings.Contains(s.Problem, c.problem) {
			t.Errorf("%s: problem %q, want %q", c.name, s.Problem, c.problem)
		}
	}
}

// nasSnap: a snapshot with immich on the given node states.
func nasSnap(states ...state.NASNodeState) state.NASSnapshot {
	snap := state.NASSnapshot{Configured: true, Server: "192.0.2.5", Options: defaultNFSOptions}
	for _, s := range states {
		snap.Nodes = append(snap.Nodes, state.Node{Name: s.Node, Online: true})
	}
	snap.Apps = []state.NASApp{{Name: "immich", Export: "/mnt/tank/data/immich", Exported: state.Yes, Nodes: states}}
	return snap
}

func goodNode(n string) state.NASNodeState {
	return state.NASNodeState{Node: n, Checked: true, Unit: state.UnitCurrent, Mounted: true,
		Source: "192.0.2.5:/mnt/tank/data/immich", SourceMatches: true, Marker: state.Yes}
}

func TestPlanNAS(t *testing.T) {
	with := func(n string, f func(*state.NASNodeState)) state.NASNodeState { s := goodNode(n); f(&s); return s }
	type want struct {
		actions  map[string]map[string]nasAction
		markers  []string
		steps    []string // Target: Action
		warnings []string // substrings
		blockers []string // substrings
	}
	cases := []struct {
		name string
		snap state.NASSnapshot
		want want
	}{
		{"nothing to do", nasSnap(goodNode("pve1"), goodNode("pve2")), want{}},
		{"unit missing", nasSnap(goodNode("pve1"), with("pve2", func(s *state.NASNodeState) {
			s.Unit, s.Mounted, s.SourceMatches, s.Source, s.Marker = state.UnitMissing, false, false, "", state.Unknown
		})), want{
			actions: map[string]map[string]nasAction{"pve2": {"immich": nasInstall}},
			steps:   []string{"pve2: Install the mount unit for immich"},
		}},
		{"stale unit", nasSnap(with("pve1", func(s *state.NASNodeState) { s.Unit = state.UnitStale })), want{
			actions: map[string]map[string]nasAction{"pve1": {"immich": nasReplace}},
			steps:   []string{"pve1: Replace the mount unit for immich (settings changed) and remount"},
		}},
		{"not mounted", nasSnap(with("pve1", func(s *state.NASNodeState) {
			s.Mounted, s.SourceMatches, s.Source, s.Marker = false, false, "", state.Unknown
		})), want{
			actions: map[string]map[string]nasAction{"pve1": {"immich": nasMount}},
			markers: []string{"immich"},
			steps:   []string{"pve1: Mount immich", "immich: Create the .nas marker"},
		}},
		{"marker missing", nasSnap(with("pve1", func(s *state.NASNodeState) { s.Marker = state.No }), with("pve2", func(s *state.NASNodeState) { s.Marker = state.No })), want{
			markers: []string{"immich"},
			steps:   []string{"immich: Create the .nas marker"},
		}},
		{"wrong source mounted", nasSnap(with("pve1", func(s *state.NASNodeState) {
			s.Source, s.SourceMatches = "192.0.2.9:/other", false
		})), want{
			actions: map[string]map[string]nasAction{"pve1": {"immich": nasRemount}},
			steps:   []string{"pve1: Remount immich from the right export"},
		}},
		{"node needs login", nasSnap(goodNode("pve1"), state.NASNodeState{Node: "pve2", NeedsLogin: true, Problem: "pve2 needs a login."}), want{
			warnings: []string{"pve2 is left out because it needs a login first"},
		}},
		{"node needs login, other node missing marker", nasSnap(with("pve1", func(s *state.NASNodeState) { s.Marker = state.No }),
			state.NASNodeState{Node: "pve2", NeedsLogin: true, Problem: "pve2 needs a login."}), want{
			markers:  []string{"immich"},
			steps:    []string{"immich: Create the .nas marker"},
			warnings: []string{"pve2 is left out"},
		}},
		{"not exported", func() state.NASSnapshot {
			s := nasSnap(with("pve1", func(s *state.NASNodeState) {
				s.Unit, s.Mounted, s.SourceMatches, s.Source, s.Marker = state.UnitMissing, false, false, "", state.Unknown
			}))
			s.Apps[0].Exported = state.No
			return s
		}(), want{
			actions:  map[string]map[string]nasAction{"pve1": {"immich": nasInstall}},
			markers:  []string{"immich"},
			steps:    []string{"pve1: Install the mount unit for immich", "immich: Create the .nas marker"},
			warnings: []string{"doesn't list /mnt/tank/data/immich as an NFS export"},
		}},
		{"offline node", func() state.NASSnapshot {
			s := nasSnap(goodNode("pve1"))
			s.Nodes = append(s.Nodes, state.Node{Name: "pve3"})
			return s
		}(), want{warnings: []string{"pve3 is offline"}}},
		{"not configured", state.NASSnapshot{}, want{blockers: []string{"aren't set"}}},
	}
	for _, c := range cases {
		p, w, err := planNAS(c.snap, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var steps []string
		for _, s := range p.Steps {
			steps = append(steps, s.Target+": "+s.Action)
			if s.Detail == "" {
				t.Errorf("%s: step %q without detail", c.name, s.Action)
			}
		}
		if !reflect.DeepEqual(steps, c.want.steps) {
			t.Errorf("%s: steps %q, want %q", c.name, steps, c.want.steps)
		}
		if len(w.actions) > 0 || len(c.want.actions) > 0 {
			if !reflect.DeepEqual(w.actions, c.want.actions) {
				t.Errorf("%s: actions %v, want %v", c.name, w.actions, c.want.actions)
			}
		}
		if !reflect.DeepEqual(w.markers, c.want.markers) {
			t.Errorf("%s: markers %v, want %v", c.name, w.markers, c.want.markers)
		}
		for _, sub := range c.want.warnings {
			if !strings.Contains(strings.Join(p.Warnings, "\n"), sub) {
				t.Errorf("%s: no warning %q in %q", c.name, sub, p.Warnings)
			}
		}
		for _, sub := range c.want.blockers {
			if !strings.Contains(strings.Join(p.Blockers, "\n"), sub) {
				t.Errorf("%s: no blocker %q in %q", c.name, sub, p.Blockers)
			}
		}
		if len(c.want.blockers) == 0 && len(p.Blockers) > 0 {
			t.Errorf("%s: unexpected blockers %q", c.name, p.Blockers)
		}
		if p.Run != nil {
			t.Errorf("%s: planNAS must not attach Run", c.name)
		}
	}
	if _, _, err := planNAS(nasSnap(goodNode("pve1")), []string{"nosuchapp"}); err == nil {
		t.Error("unknown app accepted")
	}
}

func TestSettingsMapping(t *testing.T) {
	c := testCfg.clone()
	c.PVEHost = "pve1"
	c.NASPaths["OLD_APP"] = "/mnt/tank/old"
	s := settingsFromConfig("/x/config", true, c, []string{"immich", "navidrome"})
	if !reflect.DeepEqual(s.NASPaths, map[string]string{"navidrome": "/mnt/tank/media/music"}) {
		t.Errorf("NASPaths: %v", s.NASPaths)
	}
	if !reflect.DeepEqual(s.StaleOverrides, []string{"NAS_PATH_OLD_APP"}) {
		t.Errorf("stale: %v", s.StaleOverrides)
	}
	// Round trip keeps everything, including the stale override.
	got, errs := configFromSettings(s, c, []string{"immich", "navidrome"})
	if len(errs) > 0 || !reflect.DeepEqual(got, c) {
		t.Errorf("round trip: %+v %v", got, errs)
	}
	// Removing the stale override drops it; clearing a path resets it; a new
	// custom path is added under the uppercased key.
	s.StaleOverrides = nil
	s.NASPaths = map[string]string{"navidrome": "", "immich": "/mnt/tank/photos/"}
	got, errs = configFromSettings(s, c, []string{"immich", "navidrome"})
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	if !reflect.DeepEqual(got.NASPaths, map[string]string{"IMMICH": "/mnt/tank/photos"}) {
		t.Errorf("paths: %v", got.NASPaths)
	}
	// A pasted web address becomes its host.
	s.PVEHost = "https://pve1.example.invalid:8006/"
	if got, errs = configFromSettings(s, c, []string{"immich"}); len(errs) > 0 || got.PVEHost != "pve1.example.invalid" {
		t.Errorf("url host: %+v %v", got, errs)
	}
	// Field errors name the field and say what a valid value looks like.
	bad := state.Settings{PVEHost: "root@pve1", NASServer: "nas server", NASExportBase: "relative", NFSOptions: "a b",
		NASPaths: map[string]string{"immich": "/a/../b", "ghost": "/x"}}
	_, errs = configFromSettings(bad, nil, []string{"immich"})
	fields := map[string]bool{}
	for _, e := range errs {
		fields[e.Field] = true
		if !strings.HasSuffix(e.Message, ".") || len(e.Message) < 20 {
			t.Errorf("message not a sentence: %q", e.Message)
		}
	}
	for _, f := range []string{state.FieldPVEHost, state.FieldNASServer, state.FieldNASExportBase, state.FieldNFSOptions,
		state.FieldNASPathPrefix + "immich", state.FieldNASPathPrefix + "ghost"} {
		if !fields[f] {
			t.Errorf("no error for %s: %+v", f, errs)
		}
	}
	if _, errs := configFromSettings(state.Settings{}, nil, nil); len(errs) != 1 || errs[0].Field != state.FieldPVEHost {
		t.Errorf("empty settings: %+v", errs)
	}
	// Empty NFS options fall back to the default.
	if got, errs := configFromSettings(state.Settings{PVEHost: "pve1"}, nil, nil); len(errs) > 0 || got.NFSOptions != defaultNFSOptions {
		t.Errorf("default options: %+v %v", got, errs)
	}
}

func TestMarkerResultAndErrors(t *testing.T) {
	e := nasExpectFor(testCfg, "navidrome")
	for _, bad := range []string{"", "created", "created\t\t\nextra\t\t", "weird\t\t", "refused\tother\t", "a\tb\tc\td"} {
		if _, err := parseMarkerResult([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	for in, want := range map[string]string{
		"created\t\t\n":                   "",
		"exists\t\t\n":                    "",
		"refused\tnotmounted\t\n":         "would have landed in the node's local folder",
		"refused\tfstype\text4\n":         "is a ext4 mount, not NFS",
		"refused\tsource\t192.0.2.9:/x\n": "has 192.0.2.9:/x mounted at /mnt/nas/navidrome",
		"invisible\t\t\n":                 "Mapall User and Mapall Group",
		"timeout\t\t\n":                   "didn't answer within",
		"failed\t\ttouch: cannot touch './.nas': Read-only file system\n": "is read-only. In TrueNAS, edit that NFS share and turn off Read Only, run this again to create the marker, then turn Read Only back on.",
		"failed\t\ttouch: cannot touch './.nas': Permission denied\n":     "permission denied. The NFS share for /mnt/tank/media/music has to map every request",
		"failed\t\ttouch: cannot touch './.nas': Stale file handle\n":     "is stale",
		"failed\t\tsomething odd\n":                                       "failed: something odd.",
	} {
		r, err := parseMarkerResult([]byte(in))
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		got := markerError(r, "navidrome", "pve1", e)
		switch {
		case want == "" && got != nil:
			t.Errorf("%q: unexpected error %v", in, got)
		case want != "" && (got == nil || !strings.Contains(got.Error(), want)):
			t.Errorf("%q: got %v, want %q", in, got, want)
		}
	}
}

// TestMarkerScript runs the marker script with fake findmnt and touch: it
// must create the marker only in a verified NFS mount of the right export,
// and never in a local folder.
func TestMarkerScript(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	if _, err := exec.LookPath("timeout"); err != nil {
		t.Skip("no timeout")
	}
	realTouch, err := exec.LookPath("touch")
	if err != nil {
		t.Skip("no touch")
	}
	bin := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!"+bash+"\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// findmnt -n -r -o COL -T .: answers from FAKE_* for the mounted dir,
	// else as the root filesystem.
	write("findmnt", `col=$4
if [[ $PWD == "$FAKE_TARGET" ]]; then t=$FAKE_TARGET f=$FAKE_FSTYPE s=$FAKE_SOURCE; else t=/ f=ext4 s=/dev/sda1; fi
case $col in TARGET) echo "$t" ;; FSTYPE) echo "$f" ;; SOURCE) echo "$s" ;; esac
`)
	write("touch", `if [[ -n ${FAKE_TOUCH_ERR-} ]]; then echo "touch: cannot touch '$2': $FAKE_TOUCH_ERR" >&2; exit 1; fi
exec `+realTouch+` "$@"
`)
	expect := "192.0.2.5:/mnt/tank/data/immich"
	run := func(where string, env ...string) markerResult {
		t.Helper()
		c := exec.Command(bash, "-s")
		c.Stdin = strings.NewReader(markerScript(where, expect))
		c.Env = append([]string{"PATH=" + bin + ":" + os.Getenv("PATH")}, env...)
		out, err := c.Output()
		if err != nil {
			t.Fatalf("script: %v", err)
		}
		r, err := parseMarkerResult(out)
		if err != nil {
			t.Fatalf("result %q: %v", out, err)
		}
		return r
	}
	mk := func() string { d := t.TempDir(); return d }
	nfs := func(d string) []string {
		return []string{"FAKE_TARGET=" + d, "FAKE_FSTYPE=nfs4", "FAKE_SOURCE=" + expect}
	}
	exists := func(d string) bool { _, err := os.Stat(filepath.Join(d, nasMarker)); return err == nil }

	d := mk()
	if r := run(d, nfs(d)...); r.Status != "created" || !exists(d) {
		t.Errorf("good mount: %+v", r)
	}
	if r := run(d, nfs(d)...); r.Status != "exists" {
		t.Errorf("second run: %+v", r)
	}
	d = mk()
	if r := run(d); r.Status != "refused" || r.Kind != "notmounted" || exists(d) {
		t.Errorf("local folder: %+v, marker created: %v", r, exists(d))
	}
	if r := run(filepath.Join(d, "missing")); r.Status != "refused" || r.Kind != "notmounted" {
		t.Errorf("missing dir: %+v", r)
	}
	if r := run(d, "FAKE_TARGET="+d, "FAKE_FSTYPE=ext4", "FAKE_SOURCE=/dev/sdb1"); r.Status != "refused" || r.Kind != "fstype" || r.Detail != "ext4" || exists(d) {
		t.Errorf("not nfs: %+v", r)
	}
	if r := run(d, "FAKE_TARGET="+d, "FAKE_FSTYPE=nfs", "FAKE_SOURCE=192.0.2.9:/other"); r.Status != "refused" || r.Kind != "source" || exists(d) {
		t.Errorf("wrong source: %+v", r)
	}
	if r := run(d, append(nfs(d), "FAKE_TOUCH_ERR=Read-only file system")...); r.Status != "failed" || !strings.Contains(r.Detail, "Read-only file system") || exists(d) {
		t.Errorf("read-only: %+v", r)
	}
}

func TestLoginNeeded(t *testing.T) {
	c := newCluster(&Config{PVEHost: "pve-entry"}, false)
	for stderr, want := range map[string]bool{
		"root@pve-entry: Permission denied (publickey,password).":                                                           true,
		"No ED25519 host key is known for pve-entry and you have requested strict checking.\nHost key verification failed.": true,
		"@@@ WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED! @@@\nHost key verification failed.":                           false,
		"ssh: connect to host pve-entry port 22: No route to host":                                                          false,
	} {
		ln := c.loginNeeded("", stderr)
		if (ln != nil) != want {
			t.Errorf("%q: %v", stderr, ln)
		}
		if ln != nil && (ln.Node != "pve-entry" || !strings.HasSuffix(ln.Reason, ".")) {
			t.Errorf("%q: %+v", stderr, ln)
		}
	}
	why := c.loginWhy("pve2")
	for _, sub := range []string{"pve2", "root's password on pve2", "nixlxc never sees or stores it", "authorized_keys"} {
		if !strings.Contains(why, sub) {
			t.Errorf("loginWhy lacks %q: %s", sub, why)
		}
	}
}

func TestParseCTMountsAndShowmount(t *testing.T) {
	got, err := parseCTMounts([]byte(`{"hostname":"music","mp0":"/mnt/nas/navidrome,mp=/srv/music,ro=1,shared=1","mp1":"volume=/mnt/nas/x,mp=/y","net0":"name=eth0"}`))
	if err != nil || !reflect.DeepEqual(got, []string{"/mnt/nas/navidrome", "/mnt/nas/x"}) {
		t.Errorf("mounts: %v %v", got, err)
	}
	if _, err := parseCTMounts([]byte("not json")); err == nil {
		t.Error("bad JSON accepted")
	}
	ex := parseShowmount([]byte("Export list for 192.0.2.5:\n/mnt/tank/data/immich 192.0.2.0/24\n/mnt/tank/media/music/ *\n$(evil) x\n\n"))
	if !reflect.DeepEqual(ex, map[string]bool{"/mnt/tank/data/immich": true, "/mnt/tank/media/music": true}) {
		t.Errorf("exports: %v", ex)
	}
}

func TestNASUses(t *testing.T) {
	c, _ := parseContainerConf(strings.NewReader("MP0=/mnt/nas/navidrome,mp=/srv/music,ro=1,shared=1\nMP1=/srv/local,mp=/x\n"), "t")
	got := nasUses("music", c)
	want := []state.NASUse{{Host: "music", App: "navidrome", NodePath: "/mnt/nas/navidrome", Path: "/srv/music", ReadOnly: true}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%+v", got)
	}
}

func TestAuditToStateHasNoValues(t *testing.T) {
	tm, err := parseTemplate(strings.NewReader("# gen: base64-32\nA={{ pass://V/item/A }}\nB={{ pass://V/item/B }}\nC={{ pass://V/item/C }}\nD={{ pass://V/item/D }}\n"), "secrets/common/x.env.tmpl")
	if err != nil {
		t.Fatal(err)
	}
	const secret = "SUPER-SECRET-VALUE-0123456789"
	a := &itemAudit{t: tm, state: stIssues, ids: []string{"id1"}, oldID: "id1", need: []string{"B"},
		current:     map[string]string{"A": secret, "C": "none", "D": secret},
		notHidden:   map[string]string{"D": "text"},
		placeholder: map[string]string{"C": "none"},
		stale:       []string{"OLD"}}
	ia := auditToState(a, []string{"music"})
	dump := strings.Join(append(append(ia.Issues, ia.Notes...), ia.Stale...), "\n")
	for _, f := range ia.Fields {
		dump += f.Name + f.What + f.GetIt
	}
	if strings.Contains(dump, secret) {
		t.Fatal("a value reached the state type")
	}
	states := map[string]state.FieldState{}
	for _, f := range ia.Fields {
		states[f.Name] = f.State
	}
	if !reflect.DeepEqual(states, map[string]state.FieldState{"A": state.FieldOK, "B": state.FieldMissing, "C": state.FieldPlaceholder, "D": state.FieldNotHidden}) {
		t.Errorf("states: %v", states)
	}
	if ia.State != state.ItemIssues || !ia.Common || !ia.Fields[0].CanGenerate || ia.Fields[1].CanGenerate {
		t.Errorf("audit: %+v", ia)
	}
	if !reflect.DeepEqual(ia.Stale, []string{"OLD"}) || len(ia.Issues) != 3 {
		t.Errorf("issues: %q", ia.Issues)
	}
	dup := auditToState(&itemAudit{t: tm, state: stDuplicate, ids: []string{"a", "b"}}, nil)
	if dup.State != state.ItemDuplicate || !reflect.DeepEqual(dup.DuplicateIDs, []string{"a", "b"}) || dup.Fields[0].State != state.FieldUnknown {
		t.Errorf("duplicate: %+v", dup)
	}
}

func TestCheckSecretWrite(t *testing.T) {
	tm, _ := parseTemplate(strings.NewReader("# gen: base64-32\nA={{ pass://V/item/A }}\nB={{ pass://V/item/B }}\n"), "secrets/x/y.env.tmpl")
	for name, c := range map[string]struct {
		f  map[string]state.FieldInput
		ok bool
	}{
		"one of two fields": {map[string]state.FieldInput{"B": {Value: "x"}}, true},
		"generated":         {map[string]state.FieldInput{"A": {Generate: true}}, true},
		"store as it is":    {nil, true},
		"unknown field":     {map[string]state.FieldInput{"Z": {Value: "x"}}, false},
		"cannot generate":   {map[string]state.FieldInput{"B": {Generate: true}}, false},
		"empty value":       {map[string]state.FieldInput{"B": {}}, false},
		"line break":        {map[string]state.FieldInput{"B": {Value: "a\nb"}}, false},
	} {
		if err := checkSecretWrite(tm, state.SecretWrite{Fields: c.f}); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}
