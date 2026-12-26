package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KleinDev0/NixOS/cli/state"
)

func TestConsoleMode(t *testing.T) {
	for config, want := range map[string]bool{
		`{"hostname":"music"}`: true, // Proxmox's default, tty
		`{"cmode":"tty"}`:      true,
		`{"cmode":"console"}`:  true,
		`{"cmode":"shell"}`:    false,
	} {
		if got, err := needsConsoleMode([]byte(config)); err != nil || got != want {
			t.Errorf("%s: %v %v", config, got, err)
		}
	}
	if _, err := needsConsoleMode([]byte("not json")); err == nil {
		t.Error("bad JSON accepted")
	}
}

// fakeCommand puts a shell script on the PATH under that name, and gives
// nixlxc a private directory of its own.
func fakeCommand(t *testing.T, name, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	fresh := func() {
		drainCleanups()
		rt.mu.Lock()
		if rt.dir != "" {
			os.RemoveAll(rt.dir)
		}
		rt.dir = ""
		rt.mu.Unlock()
	}
	fresh()
	t.Cleanup(fresh)
}

// What a deploy says when the certificates' setup is not far enough. The
// setup is on the Certs tab, so a hint to change BRIDGE would be wrong.
func TestPreflightCertificates(t *testing.T) {
	root := t.TempDir()
	r := &Repo{Root: root}
	bridges := filepath.Join(root, "bridges")
	// Answers the two scripts that look for a bridge, their last argument.
	fakeCommand(t, "ssh", `for last; do :; done
has() { grep -qx "${last##* }" '`+bridges+`'; }
case $last in
*nixlxc-preflight*) echo path=/image; echo present=yes; echo store=local-lvm; ! has || echo bridge=yes ;;
*nixlxc-bridge*) ! has || echo yes ;;
esac
`)
	put := func(name, text string) {
		t.Helper()
		p := filepath.Join(root, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put(tlsSettingsFile, `{"domain":"c2","bridge":"certnet","zone":"certs","tag":50,"mtu":1450,"prefixLength":24,"addresses":{"ca":"10.50.0.2","music":"10.50.0.3"}}`)
	put("hosts/ca/container.conf", "BRIDGE=certnet\nOFFLINE=yes\n")
	put("hosts/music/container.conf", "")
	put("hosts/other/container.conf", "")

	const (
		step1 = "pve1 doesn't have the certificate network (certnet) yet. Create it on the Certs tab, step 1."
		step2 = "there is no root certificate yet. Make it on the Certs tab, step 2."
		own   = "pve1 has no network bridge called vmbr0. Set BRIDGE in "
	)
	cl := newCluster(&Config{PVEHost: "pve1"}, false)
	for _, c := range []struct {
		name, host, bridges string
		root                bool
		want                []string
	}{
		{"ca before anything", "ca", "vmbr0", false, []string{step1, step2}},
		{"ca without a root", "ca", "vmbr0 certnet", false, []string{step2}},
		{"ca without the network", "ca", "vmbr0", true, []string{step1}},
		{"ca when all is there", "ca", "vmbr0 certnet", true, nil},
		{"a service before the root needs no network", "music", "vmbr0", false, nil},
		{"a service after it does", "music", "vmbr0", true, []string{step1}},
		{"a service with both", "music", "vmbr0 certnet", true, nil},
		{"a service with neither", "music", "eno1", true, []string{step1, own}},
		{"a host off the network", "other", "vmbr0", true, nil},
		{"a missing bridge of its own", "other", "certnet", true, []string{own}},
	} {
		put("bridges", strings.ReplaceAll(c.bridges, " ", "\n")+"\n")
		os.Remove(filepath.Join(root, rootPEMFile))
		if c.root {
			put(rootPEMFile, "a certificate")
		}
		conf, err := r.LoadConf(c.host)
		if err != nil {
			t.Fatal(err)
		}
		got, _, err := preflight(context.Background(), r, cl, &Config{}, "pve1", c.host, conf)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		ok := len(got) == len(c.want)
		for i := 0; ok && i < len(got); i++ {
			ok = strings.HasPrefix(got[i], c.host+": "+c.want[i])
		}
		if !ok {
			t.Errorf("%s: %q", c.name, got)
		}
	}
}

func caKeyTemplate(t *testing.T) *Template {
	t.Helper()
	tm, err := (&Repo{Root: ".."}).loadTemplate("../secrets/ca/step-ca-keys.env.tmpl")
	if err != nil {
		t.Fatal(err)
	}
	return tm
}

// The CA's key belongs to a certificate: nothing but the Certs tab makes it.
func TestCertsTabField(t *testing.T) {
	tm := caKeyTemplate(t)
	f := tm.Fields[0]
	if len(tm.Fields) != 1 || f.Name != intKeyField || !f.FromCertsTab() || f.CanGenerate() {
		t.Fatalf("template: %+v", tm.Fields)
	}
	ia := auditToState(&itemAudit{t: tm, state: stMissing, need: []string{intKeyField}}, []string{caHost})
	if a := ia.Fields[0]; !a.FromCertsTab || a.CanGenerate || a.State != state.FieldMissing {
		t.Errorf("audit: %+v", a)
	}
	if s := strings.Join(ia.Issues, " "); !strings.Contains(s, "Certs tab") || strings.Contains(s, "values below") {
		t.Errorf("issues: %s", s)
	}
	ia = auditToState(&itemAudit{t: tm, state: stIssues, need: []string{intKeyField}}, nil)
	if s := strings.Join(ia.Issues, " "); !strings.Contains(s, "Certs tab") || strings.Contains(s, "Fill it in") {
		t.Errorf("issues: %s", s)
	}
}

func TestSaveSecretRefusesCertsTabField(t *testing.T) {
	// A repo with only the ca host. There is no session: getting as far as
	// needing one would be a failure of its own.
	root := t.TempDir()
	tm := caKeyTemplate(t)
	text, err := os.ReadFile(tm.Path)
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string][]byte{"hosts/ca/default.nix": nil, tm.Rel: text} {
		p := filepath.Join(root, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b := &backend{repo: &Repo{Root: root}}
	for name, in := range map[string]state.FieldInput{"typed": {Value: "typed-value"}, "generated": {Generate: true}} {
		_, err := b.SaveSecret(context.Background(), state.SecretWrite{Vault: tm.Vault, Item: tm.Item, Fields: map[string]state.FieldInput{intKeyField: in}})
		if err == nil || !strings.Contains(err.Error(), "The Certs tab makes both") || strings.Contains(err.Error(), "typed-value") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Storing the item again as it is stays possible: it hides the field.
	if err := checkSecretWrite(tm, state.SecretWrite{}); err != nil {
		t.Error(err)
	}
}

// Line mode skips it. There is no session and no terminal here, so a prompt
// or a write would fail.
func TestLineModeSkipsCertsTabField(t *testing.T) {
	tm := caKeyTemplate(t)
	missing := func() *itemAudit {
		return &itemAudit{t: tm, state: stMissing, need: []string{intKeyField}, current: map[string]string{}}
	}
	if err := fixAll(nil, []*itemAudit{missing()}, caHost); err != nil {
		t.Errorf("fix: %v", err)
	}
	all := map[string]bool{intKeyField: true}
	if err := writeItem(nil, missing(), all); err != nil {
		t.Errorf("update, missing: %v", err)
	}
	if err := writeItem(nil, &itemAudit{t: tm, state: stOK, current: map[string]string{intKeyField: "x"}}, all); err != nil {
		t.Errorf("update, present: %v", err)
	}
}

// The Certs tab's own way in: it stores the key and reads it back.
func TestStoreKeyInCertsTabField(t *testing.T) {
	dir := t.TempDir()
	fakeCommand(t, "pass-cli", `d='`+dir+`'
case "$1 $2" in
"item list") echo '{"items":[]}' ;;
"item create") cat >"$d/item"; echo id-1 ;;
"inject --in-file") printf 'V0=%s\n' "$(sed 's/.*"value":"\([^"]*\)".*/\1/' "$d/item")" >"$5" ;;
*) exit 1 ;;
esac
`)
	k, err := newCAKeys("c2", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := storeKey(&PassSession{dir: dir, work: t.TempDir(), ctx: context.Background()}, caKeyTemplate(t), k.intKey); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "item"))
	want, _ := encodeKey(k.intKey)
	if !strings.Contains(string(b), want) || !strings.Contains(string(b), `"title":"`+intKeyField+`"`) {
		t.Error("the key was not stored in its field")
	}
}
