package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseContainerConf(t *testing.T) {
	c, err := parseContainerConf(strings.NewReader(`# comment
  # indented comment

CORES=4
MEMORY=8192
MP0=/mnt/nas/immich,mp=/var/lib/immich,shared=1
MP2=/srv/local,mp=/data
VLAN=20
HWADDR=BC:24:11:00:00:01
`), "test.conf")
	if err != nil {
		t.Fatal(err)
	}
	if c["CORES"] != "4" || c["MEMORY"] != "8192" || c["DISK"] != "16" || c["BRIDGE"] != "vmbr0" {
		t.Errorf("values/defaults wrong: %v", c)
	}
	if got := c.NASSources(); !reflect.DeepEqual(got, []string{"/mnt/nas/immich"}) {
		t.Errorf("NASSources = %v", got)
	}
	args := strings.Join(pctCreateArgs("105", "immich", c), " ")
	for _, want := range []string{
		"create 105 local:vztmpl/nixos-lxc-template.tar.xz --hostname immich",
		"--ostype unmanaged --unprivileged 1 --features nesting=1",
		"--cores 4 --memory 8192 --swap 512 --rootfs local-lvm:16",
		"--net0 name=eth0,bridge=vmbr0,ip=dhcp,tag=20,hwaddr=BC:24:11:00:00:01",
		"--onboot 1 --cmode console --dev0 /dev/net/tun",
		"--mp0 /mnt/nas/immich,mp=/var/lib/immich,shared=1 --mp2 /srv/local,mp=/data",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("pct create args missing %q:\n%s", want, args)
		}
	}
	if strings.Contains(args, "--mp1") {
		t.Errorf("empty MP1 must not be passed")
	}

	bad := map[string]string{
		"unknown key":   "FOO=1\n",
		"lowercase key": "cores=1\n",
		"no equals":     "CORES\n",
		"shell":         "CORES=$(id)\n",
		"bad number":    "MEMORY=lots\n",
		"bad mac":       "HWADDR=zz\n",
		"space in mp":   "MP0=/a b,mp=/c\n",
		"quote":         "BRIDGE='vmbr0'\n",
		"onboot":        "ONBOOT=yes\n",
		"export":        "export CORES=1\n",
	}
	for name, in := range bad {
		if _, err := parseContainerConf(strings.NewReader(in), "x"); err == nil {
			t.Errorf("%s: expected an error for %q", name, in)
		}
	}
}

func TestParseTemplate(t *testing.T) {
	in := `# Header comment, ignored.
# References only.

# What: The first value,
#   continued here.
# Get it: From somewhere.
# gen: base64-32
FIRST={{ pass://PassCLI/host-svc/FIRST }}
SECOND={{ pass://PassCLI/host-svc/SECOND_FIELD }}

# What: Third.
# A plain comment in between.
#   not a continuation after a plain comment
THIRD={{ pass://PassCLI/host-svc/THIRD }}
`
	tp, err := parseTemplate(strings.NewReader(in), "t.env.tmpl")
	if err != nil {
		t.Fatal(err)
	}
	if tp.Vault != "PassCLI" || tp.Item != "host-svc" || len(tp.Fields) != 3 {
		t.Fatalf("parsed %+v", tp)
	}
	f := tp.Fields[0]
	if f.Var != "FIRST" || f.Name != "FIRST" || f.What != "The first value, continued here." || f.GetIt != "From somewhere." || f.Gen != "base64-32" {
		t.Errorf("first field: %+v", f)
	}
	if g := tp.Fields[1]; g.Name != "SECOND_FIELD" || g.What != "" || g.Gen != "" {
		t.Errorf("help must not leak to the next field: %+v", g)
	}
	if h := tp.Fields[2]; h.What != "Third." {
		t.Errorf("third: %+v", h)
	}
	stripped := string(tp.Stripped())
	if strings.Contains(stripped, "#") {
		t.Errorf("stripped template has comments:\n%s", stripped)
	}
	want := "FIRST={{ pass://PassCLI/host-svc/FIRST }}\nSECOND={{ pass://PassCLI/host-svc/SECOND_FIELD }}\nTHIRD={{ pass://PassCLI/host-svc/THIRD }}\n"
	if stripped != want {
		t.Errorf("stripped:\n%s\nwant:\n%s", stripped, want)
	}

	bad := map[string]string{
		"value in template": "X=secret\n",
		"two items":         "A={{ pass://V/i1/A }}\nB={{ pass://V/i2/B }}\n",
		"two vaults":        "A={{ pass://V1/i/A }}\nB={{ pass://V2/i/B }}\n",
		"empty":             "# only comments\n",
		"unknown gen":       "# gen: hex-16\nA={{ pass://V/i/A }}\n",
		"dup var":           "A={{ pass://V/i/A }}\nA={{ pass://V/i/B }}\n",
		"no spaces":         "A={{pass://V/i/A}}\n",
		"trailing junk":     "A={{ pass://V/i/A }} x\n",
		"shell in item":     "A={{ pass://V/$(id)/A }}\n",
	}
	for name, in := range bad {
		if _, err := parseTemplate(strings.NewReader(in), "x"); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	// The error for a bad line names the key, never the value.
	_, err = parseTemplate(strings.NewReader("TOKEN=hunter2-secret\n"), "x")
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("error leaks the value: %v", err)
	}
}

// TestRepoFiles parses the real container.conf and template files (they are
// part of the nix build's source), so a broken one fails `nix flake check`.
func TestRepoFiles(t *testing.T) {
	root, _ := filepath.Abs("..")
	r := &Repo{Root: root}
	confs, _ := filepath.Glob(filepath.Join(root, "hosts", "*", "container.conf"))
	if len(confs) == 0 {
		t.Fatal("no hosts/*/container.conf found")
	}
	for _, p := range confs {
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := parseContainerConf(f, p); err != nil {
			t.Error(err)
		}
		f.Close()
	}
	tmpls, _ := filepath.Glob(filepath.Join(root, "secrets", "*", "*.env.tmpl"))
	if len(tmpls) == 0 {
		t.Fatal("no secrets/*/*.env.tmpl found")
	}
	for _, p := range tmpls {
		tp, err := r.loadTemplate(p)
		if err != nil {
			t.Error(err)
			continue
		}
		for _, f := range tp.Fields {
			if f.What == "" || f.GetIt == "" {
				t.Errorf("%s: %s has no '# What:' / '# Get it:' help", tp.Rel, f.Var)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(root, "secrets", "common", "admin-ssh.env.tmpl")); err != nil {
		t.Error("secrets/common/admin-ssh.env.tmpl is required: deploys refuse without the admin key")
	}
}

func TestHostTemplatesOverride(t *testing.T) {
	root := t.TempDir()
	write := func(p, s string) {
		p = filepath.Join(root, p)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("secrets/common/admin-ssh.env.tmpl", "K={{ pass://V/admin-ssh/K }}\n")
	write("secrets/common/shared.env.tmpl", "K={{ pass://V/shared/K }}\n")
	write("secrets/h1/shared.env.tmpl", "K={{ pass://V/h1-shared/K }}\n")
	write("secrets/h1/app.env.tmpl", "K={{ pass://V/h1-app/K }}\n")
	write("hosts/h1/default.nix", "{}")
	write("hosts/h2/default.nix", "{}")
	write("hosts/lxc-template/default.nix", "{}")
	r := &Repo{Root: root}
	ts, err := r.HostTemplates("h1")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, x := range ts {
		got = append(got, x.Item)
	}
	if !reflect.DeepEqual(got, []string{"h1-app", "h1-shared", "admin-ssh"}) {
		t.Errorf("h1 templates: %v", got)
	}
	hosts, _ := r.Hosts()
	if !reflect.DeepEqual(hosts, []string{"h1", "h2"}) {
		t.Errorf("hosts: %v", hosts)
	}
	all, _ := r.AllTemplates()
	if len(all) != 4 {
		t.Errorf("AllTemplates: %d", len(all))
	}
}

func TestParseResources(t *testing.T) {
	data := []byte(`[
	 {"type":"lxc","vmid":100,"name":"headscale","node":"pve2","status":"running","id":"lxc/100"},
	 {"type":"qemu","vmid":101,"name":"music","node":"pve1","status":"running"},
	 {"type":"lxc","vmid":"102","name":"music","node":"pve1","status":"stopped"},
	 {"type":"lxc","vmid":103,"node":"pve1","status":"stopped"},
	 {"type":"lxc","vmid":104,"name":"immich","node":"pve1","status":"running"},
	 {"type":"lxc","vmid":105,"name":"immich","node":"pve2","status":"stopped"}
	]`)
	ix, err := parseResources(data)
	if err != nil {
		t.Fatal(err)
	}
	ct, ok, err := ix.Find("headscale")
	if err != nil || !ok || ct.VMID != "100" || ct.Node != "pve2" || ct.Status != "running" {
		t.Errorf("headscale: %+v %v %v", ct, ok, err)
	}
	ct, ok, err = ix.Find("music") // the qemu VM with the same name is ignored
	if err != nil || !ok || ct.VMID != "102" || ct.Status != "stopped" {
		t.Errorf("music: %+v %v %v", ct, ok, err)
	}
	if _, ok, err := ix.Find("nope"); ok || err != nil {
		t.Errorf("nope found")
	}
	if _, _, err := ix.Find("immich"); err == nil || !strings.Contains(err.Error(), "104 on pve1, 105 on pve2") {
		t.Errorf("duplicates not reported: %v", err)
	}
	if ix.byID["103"].Node != "pve1" {
		t.Errorf("unnamed container missing from byID")
	}

	for name, bad := range map[string]string{
		"not json":  `{`,
		"object":    `{"data":[]}`,
		"bad vmid":  `[{"type":"lxc","vmid":"1;id","name":"x","node":"pve1"}]`,
		"bad node":  `[{"type":"lxc","vmid":100,"name":"x","node":"-oProxyCommand=id"}]`,
		"no node":   `[{"type":"lxc","vmid":100,"name":"x"}]`,
		"float id":  `[{"type":"lxc","vmid":1.5,"name":"x","node":"pve1"}]`,
		"neg vmid":  `[{"type":"lxc","vmid":-100,"name":"x","node":"pve1"}]`,
		"node \\n":  `[{"type":"lxc","vmid":100,"name":"x","node":"pve1\n"}]`,
		"vmid null": `[{"type":"lxc","vmid":null,"name":"x","node":"pve1"}]`,
	} {
		if _, err := parseResources([]byte(bad)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestParseNodesAndNextID(t *testing.T) {
	ns, err := parseNodes([]byte(`[{"node":"pve2","status":"online"},{"node":"pve1","status":"online"},{"node":"pve3","status":"offline"}]`))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ns, []Node{{"pve1", true}, {"pve2", true}, {"pve3", false}}) {
		t.Errorf("nodes: %v", ns)
	}
	if _, err := parseNodes([]byte(`[{"node":"a b","status":"online"}]`)); err == nil {
		t.Error("bad node name accepted")
	}
	for in, want := range map[string]string{"105\n": "105", `"106"`: "106", " 107 ": "107"} {
		if got, err := parseNextID([]byte(in)); err != nil || got != want {
			t.Errorf("nextid %q: %q %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "abc", "1;id", "99"} {
		if _, err := parseNextID([]byte(bad)); err == nil {
			t.Errorf("nextid %q accepted", bad)
		}
	}
}

func TestParseSelection(t *testing.T) {
	ok := map[string][]int{
		"1":       {0},
		"1 3":     {0, 2},
		"3,1":     {2, 0},
		"1, 3 ,3": {0, 2},
		"2-4":     {1, 2, 3},
		"4 1-2":   {3, 0, 1},
		"a":       {0, 1, 2, 3},
		"ALL":     {0, 1, 2, 3},
	}
	for in, want := range ok {
		got, err := parseSelection(in, 4, true)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("parseSelection(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "0", "5", "1-5", "3-1", "x", "1.5", "-1", "+1", "1-", "a1"} {
		if got, err := parseSelection(bad, 4, true); err == nil {
			t.Errorf("parseSelection(%q) = %v, want error", bad, got)
		}
	}
	if _, err := parseSelection("a", 4, false); err == nil {
		t.Error("'a' accepted without allowAll")
	}

	if i, err := parseChoice("", 3); i != -1 || err != nil {
		t.Errorf("empty: %d %v", i, err)
	}
	if _, err := parseChoice("Q", 3); err != errQuit {
		t.Errorf("q: %v", err)
	}
	if i, err := parseChoice(" 2 ", 3); i != 1 || err != nil {
		t.Errorf("2: %d %v", i, err)
	}
	if _, err := parseChoice("1 2", 3); err == nil {
		t.Error("two numbers accepted for one choice")
	}
	if _, err := parseChoice("1-2", 3); err == nil {
		t.Error("range accepted for one choice")
	}
}

func TestParseConfig(t *testing.T) {
	c, err := parseConfig(strings.NewReader("# comment\n\nPVE_HOST=pve1.lan\nNAS_SERVER=192.0.2.5\nNAS_EXPORT_BASE=/mnt/tank/data\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.PVEHost != "pve1.lan" || c.NASServer != "192.0.2.5" || c.NASExportBase != "/mnt/tank/data" || c.NFSOptions != defaultNFSOptions {
		t.Errorf("config: %+v", c)
	}
	// Round trip through render.
	c2, err := parseConfig(strings.NewReader(string(c.render())))
	if err != nil || !reflect.DeepEqual(c2, c) {
		t.Errorf("round trip: %+v %v", c2, err)
	}
	for name, bad := range map[string]string{
		"unknown":       "PVE_HOST=a\nFOO=b\n",
		"dup":           "PVE_HOST=a\nPVE_HOST=b\n",
		"user@":         "PVE_HOST=root@pve\n",
		"option inject": "PVE_HOST=-oProxyCommand=id\n",
		"shell":         "PVE_HOST=$(id)\n",
		"no equals":     "PVE_HOST\n",
		"bad export":    "NAS_EXPORT_BASE=relative/path\n",
		"bad opts":      "NFS_OPTIONS=a b\n",
		"lowercase":     "pve_host=a\n",
	} {
		if _, err := parseConfig(strings.NewReader(bad)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestSaveLoadConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	c := &Config{PVEHost: "pve1", NFSOptions: defaultNFSOptions}
	p, err := saveConfig(c)
	if err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(p)
	if st.Mode().Perm() != 0o600 {
		t.Errorf("config mode %o", st.Mode().Perm())
	}
	dst, _ := os.Stat(filepath.Dir(p))
	if dst.Mode().Perm() != 0o700 {
		t.Errorf("config dir mode %o", dst.Mode().Perm())
	}
	got, err := loadConfig()
	if err != nil || got.PVEHost != "pve1" {
		t.Errorf("load: %+v %v", got, err)
	}
}

func TestValidateRendered(t *testing.T) {
	if err := validateRendered([]byte("A=1\nB=x y\n")); err != nil {
		t.Error(err)
	}
	for name, bad := range map[string]string{
		"empty":      "",
		"unresolved": "A={{ pass://V/i/A }}\n",
		"pass left":  "A=pass://x\n",
		"empty val":  "A=\n",
		"multiline":  "A=line1\nline2-secret\n",
	} {
		err := validateRendered([]byte(bad))
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "line1") {
			t.Errorf("%s: error leaks a value: %v", name, err)
		}
	}
}

func TestPassJSONHelpers(t *testing.T) {
	list := []byte(`{"items":[{"id":"i1","title":"music-navidrome","share_id":"s1"},{"id":"i2","title":"other"},{"id":"i3","title":"music-navidrome","shareId":"s3"}]}`)
	ids, err := parseItemIDs(list, "music-navidrome")
	if err != nil || !reflect.DeepEqual(ids, []string{"i1", "i3"}) {
		t.Errorf("ids %v %v", ids, err)
	}
	if _, err := parseItemIDs([]byte(`[]`), "x"); err == nil {
		t.Error("no .items accepted")
	}
	if s := shareIDFromItems(list, "i3"); s != "s3" {
		t.Errorf("shareId: %q", s)
	}
	if s := shareIDFromVaults([]byte(`{"vaults":[{"name":"Other","share_id":"x"},{"name":"PassCLI","share_id":"sv"}]}`), "PassCLI"); s != "sv" {
		t.Errorf("vault share id: %q", s)
	}
	meta := parseFieldMeta([]byte(`{"item":{"title":"x","type":"note","content":{"extra_fields":[{"name":"A","type":"hidden"},{"name":"B","type":"Text"}]}}}`))
	if !reflect.DeepEqual(meta, []fieldMeta{{"A", "hidden"}, {"B", "text"}}) {
		t.Errorf("meta: %v", meta)
	}
	state, name := parseTSStatus([]byte(`{"BackendState":"Running","Self":{"DNSName":"music.tailnet.invalid."}}`))
	if state != "Running" || name != "music.tailnet.invalid." {
		t.Errorf("ts: %s %s", state, name)
	}
	if s, _ := parseTSStatus([]byte(`garbage`)); s != "Unknown" {
		t.Errorf("ts garbage: %s", s)
	}
	if k, err := parseMintedKey([]byte(`{"key":"abc123","reusable":false}`)); err != nil || string(k) != "abc123" {
		t.Errorf("key: %s %v", k, err)
	}
	for _, bad := range []string{`{}`, `{"key":""}`, `{"key":"a b"}`, `nope`} {
		if _, err := parseMintedKey([]byte(bad)); err == nil {
			t.Errorf("key %s accepted", bad)
		}
	}
}

func TestTokenHelp(t *testing.T) {
	v := tokenHelp("viewer")
	if !strings.Contains(v, "--name proxmox-deploy --expiration 3m") || !strings.Contains(v, "--vault-name PassCLI --role viewer") {
		t.Errorf("viewer help:\n%s", v)
	}
	e := tokenHelp("editor")
	if !strings.Contains(e, "--name secrets-editor --expiration 1h") || !strings.Contains(e, "--role editor") || !strings.Contains(e, "EDITOR role") {
		t.Errorf("editor help:\n%s", e)
	}
}

func TestHostFromURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://nas.lan":             "nas.lan",
		"HTTPS://nas.lan/":            "nas.lan",
		"https://nas.lan:8443/ui/#x":  "nas.lan",
		"http://192.0.2.5:8006":       "192.0.2.5",
		"https://[2001:db8::5]:443/a": "2001:db8::5",
		"https://2001:db8::5":         "2001:db8::5",
	} {
		if got, ok := hostFromURL(in); !ok || got != want {
			t.Errorf("hostFromURL(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "nas.lan", "192.0.2.5", "/mnt/tank/data", "nfsvers=4,hard", "httpserver"} {
		if got, ok := hostFromURL(in); ok {
			t.Errorf("hostFromURL(%q) = %q, true; want not a URL", in, got)
		}
	}
}

func TestNASPayload(t *testing.T) {
	cfg := &Config{NASServer: "192.0.2.5", NASExportBase: "/mnt/tank/data", NFSOptions: defaultNFSOptions,
		NASPaths: map[string]string{"NAVIDROME": "/mnt/tank/media/music"}}
	p := nasPayload(false, cfg, []string{"immich", "navidrome"})
	for _, want := range []string{
		"check=0\n", "opts=nfsvers=4,hard,noatime\n", "apps=(immich navidrome)\n",
		"whats=(192.0.2.5:/mnt/tank/data/immich 192.0.2.5:/mnt/tank/media/music)\n",
		"What=$what\n", "app=${apps[$i]}", "what=${whats[$i]}",
		"Before=pve-guests.service", "Options=$opts,_netdev", "WantedBy=remote-fs.target", "systemd-escape -p --suffix=mount",
		"changed=()", // the remount of changed units stays
	} {
		if !strings.Contains(p, want) {
			t.Errorf("payload missing %q", want)
		}
	}
	if strings.Contains(p, "What=$what/$app") {
		t.Error("What= still appends /<app> to a single base")
	}
	if !strings.Contains(nasPayload(true, cfg, []string{"immich"}), "check=1\n") {
		t.Error("check flag")
	}

	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	// The whole payload is valid bash.
	for _, chk := range []bool{false, true} {
		c := exec.Command(bash, "-n")
		c.Stdin = strings.NewReader(nasPayload(chk, cfg, []string{"immich", "navidrome"}))
		if out, err := c.CombinedOutput(); err != nil {
			t.Errorf("bash -n: %v\n%s", err, out)
		}
	}
	// The arrays survive bash parsing element for element, even with values
	// the config validation would never allow (quoting is not the validator's job).
	odd := &Config{NASServer: "nas", NASExportBase: "/b", NFSOptions: "o",
		NASPaths: map[string]string{"X": "/a b/$(id)/'q'"}}
	head, _, _ := strings.Cut(nasPayload(true, odd, []string{"w", "x"}), "units=()")
	out, err := exec.Command(bash, "-c", head+`printf '[%s|%s]' "${apps[0]}" "${whats[0]}"; printf '[%s|%s]' "${apps[1]}" "${whats[1]}"`).Output()
	if err != nil {
		t.Fatal(err)
	}
	if want := "[w|nas:/b/w][x|nas:/a b/$(id)/'q']"; string(out) != want {
		t.Errorf("arrays: got %s, want %s", out, want)
	}
}

func TestConfigNASPaths(t *testing.T) {
	in := "PVE_HOST=pve1\nNAS_SERVER=192.0.2.5\nNAS_EXPORT_BASE=/mnt/tank/data\n" +
		"NAS_PATH_NAVIDROME=/mnt/tank/media/music\nNAS_PATH_OLD_APP2=/mnt/tank/old\n"
	c, err := parseConfig(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if p, custom := c.NASExport("navidrome"); p != "/mnt/tank/media/music" || !custom {
		t.Errorf("navidrome: %s %v", p, custom)
	}
	if p, custom := c.NASExport("immich"); p != "/mnt/tank/data/immich" || custom {
		t.Errorf("immich: %s %v", p, custom)
	}
	if p, custom := c.NASExport("old-app2"); p != "/mnt/tank/old" || !custom {
		t.Errorf("dash/upper mapping: %s %v", p, custom)
	}
	if got := c.unusedNASPaths([]string{"immich", "navidrome"}); !reflect.DeepEqual(got, []string{"NAS_PATH_OLD_APP2"}) {
		t.Errorf("unused: %v", got)
	}
	// Round trip through render, and through save/load.
	c2, err := parseConfig(strings.NewReader(string(c.render())))
	if err != nil || !reflect.DeepEqual(c2, c) {
		t.Errorf("render round trip: %+v %v", c2, err)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if _, err := saveConfig(c); err != nil {
		t.Fatal(err)
	}
	c3, err := loadConfig()
	if err != nil || !reflect.DeepEqual(c3, c) {
		t.Errorf("save/load round trip: %+v %v", c3, err)
	}
	// set / reset, and clone doesn't share the map.
	d := c.clone()
	d.setNASPath("navidrome", "")
	d.setNASPath("immich", "/mnt/tank/photos")
	if _, custom := c.NASExport("navidrome"); !custom {
		t.Error("clone shares the overrides map")
	}
	if p, _ := d.NASExport("navidrome"); p != "/mnt/tank/data/navidrome" {
		t.Errorf("reset: %s", p)
	}
	if p, custom := d.NASExport("immich"); p != "/mnt/tank/photos" || !custom {
		t.Errorf("set: %s", p)
	}
	if d.validate() != nil {
		t.Error("valid override rejected")
	}

	for name, bad := range map[string]string{
		"relative":       "NAS_PATH_X=media/music\n",
		"dotdot":         "NAS_PATH_X=/mnt/../etc\n",
		"space":          "NAS_PATH_X=/mnt/a b\n",
		"shell":          "NAS_PATH_X=/mnt/$(id)\n",
		"quote":          "NAS_PATH_X='/mnt/a'\n",
		"trailing junk":  "NAS_PATH_X=/mnt/a;rm\n",
		"comma":          "NAS_PATH_X=/mnt/a,b\n",
		"empty":          "NAS_PATH_X=\n",
		"no app":         "NAS_PATH_=/mnt/a\n",
		"lowercase key":  "NAS_PATH_x=/mnt/a\n",
		"leading _":      "NAS_PATH__X=/mnt/a\n",
		"dup":            "NAS_PATH_X=/mnt/a\nNAS_PATH_X=/mnt/b\n",
		"colon (server)": "NAS_PATH_X=nas:/mnt/a\n",
	} {
		if _, err := parseConfig(strings.NewReader(bad)); err == nil {
			t.Errorf("%s: accepted %q", name, bad)
		}
	}
	// A bad path set through the guided flow fails at save time too.
	e := c.clone()
	e.NASPaths["Y"] = "/a b"
	if _, err := saveConfig(e); err == nil {
		t.Error("saveConfig accepted an invalid override")
	}
}
