package main

// The Certs tab from the first step to the last, and a renewal, against the
// stub cluster: the backend in-process, as the dashboard drives it.
// NIXLXC_E2E=1 go test -run E2ECerts

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/KleinDev0/NixOS/cli/state"
)

const e2eOIDC = "FAKE-OIDC-CLIENT-0123456789"

// inProcess is a backend in this process, as under the dashboard.
func (e *env) inProcess(t *testing.T) (*backend, *recFrontend) {
	t.Helper()
	for _, kv := range e.env {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	t.Setenv("STUB_ALLOW_BATCH_MASTER", "1")
	t.Setenv("NIXLXC_REPO", e.repo)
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
	repo, err := findRepo()
	if err != nil {
		t.Fatal(err)
	}
	b := newBackend(repo).(*backend)
	fe := &recFrontend{}
	b.Attach(fe)
	t.Cleanup(func() {
		b.Logout()
		fresh()
		setUIOwnsTerminal(false)
	})
	return b, fe
}

// vaultItem: the stub's file of a Proton Pass item, and its fields.
func (e *env) vaultItem(title string) (file string, fields map[string]string) {
	e.t.Helper()
	for _, it := range e.vault() {
		if it.Title == title {
			if file != "" {
				e.t.Fatalf("two items are called %s", title)
			}
			file, fields = it.file, map[string]string{}
			for _, f := range it.Fields {
				fields[f["name"]] = f["value"]
			}
		}
	}
	return file, fields
}

type e2eItem struct {
	file   string
	ID     string              `json:"id"`
	Title  string              `json:"title"`
	Vault  string              `json:"vault"`
	Share  string              `json:"share_id"`
	Fields []map[string]string `json:"fields"`
}

func (e *env) vault() (out []e2eItem) {
	files, _ := filepath.Glob(filepath.Join(e.stub, "vault", "*.json"))
	for _, f := range files {
		it := e2eItem{file: f}
		readJSONFile(e.t, f, &it)
		out = append(out, it)
	}
	return out
}

func TestE2ECerts(t *testing.T) {
	e := setupEnv(t)
	// Back to before the first step: no network, no keys, no certificates.
	for _, f := range []string{rootPEMFile, rootDERFile, intermediateFile} {
		run(t, e.repo, "git", "rm", "-q", "-f", f)
	}
	run(t, e.repo, "git", "commit", "-q", "-m", "before the certificates")
	run(t, e.repo, "git", "push", "-q", "origin", "main")
	run(t, e.repo, "git", "remote", "set-head", "origin", "main")
	os.Remove(filepath.Join(e.stub, "sdn.json"))
	os.Remove(filepath.Join(e.stub, "vault", "item-5.json"))
	for _, n := range []string{"pve1", "pve2"} {
		os.RemoveAll(filepath.Join(e.stub, "nodes", n, "net", "certnet"))
	}
	t.Setenv("STUB_PUBLIC", "1")
	b, _ := e.inProcess(t)
	top := t
	// sub runs a stage; the helpers below report to it.
	sub := func(name string, fn func(t *testing.T)) {
		top.Run(name, func(st *testing.T) {
			t, e.t = st, st
			defer func() { t, e.t = top, top }()
			fn(st)
		})
	}
	ctx := context.Background()
	created := func(id string) string { return readFile(t, filepath.Join(e.stub, "created", id+".json")) }

	step := func(id state.TLSStepID) state.TLSStep {
		t.Helper()
		snap, err := b.TLS(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range snap.Steps {
			if s.ID == id {
				return s
			}
		}
		t.Fatalf("no step %s", id)
		return state.TLSStep{}
	}
	login := func() {
		t.Helper()
		if err := b.Login(ctx, state.Editor, e2eEditor); err != nil {
			t.Fatal(err)
		}
	}
	accept := func(p state.Plan, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if p.Run == nil || len(p.Blockers) > 0 {
			t.Fatalf("%s: blocked: %q", p.Title, p.Blockers)
		}
		pr := &recProgress{}
		if err := p.Run(ctx, pr); err != nil {
			t.Fatalf("%s: %v\n%s", p.Title, err, pr.text())
		}
		return pr.text()
	}
	actions := func(p state.Plan) string {
		var l []string
		for _, s := range p.Steps {
			l = append(l, s.Action)
		}
		return strings.Join(l, "; ")
	}
	login()

	// A service from before all this has one network card.
	accept(b.PlanDeploy(ctx, []string{"music"}, "pve1"))
	if strings.Contains(created("101"), "--net1") {
		t.Fatal("music got a second network card before there are certificates")
	}
	p, err := b.PlanDeploy(ctx, []string{"ca"}, "pve1")
	if s := strings.Join(p.Blockers, " "); err != nil || p.Run != nil || !strings.Contains(s, "Certs tab, step 1") || !strings.Contains(s, "Certs tab, step 2") {
		t.Fatalf("deploying ca too early: %q %v", p.Blockers, err)
	}

	sub("steps 1 to 3: network, keys, GitHub", func(t *testing.T) {
		if s := step(state.TLSNetwork); s.Done != state.No {
			t.Fatalf("%+v", s)
		}
		accept(b.PlanTLS(ctx, state.TLSNetwork))
		if s := step(state.TLSNetwork); s.Done != state.Yes {
			t.Fatalf("%+v", s)
		}
		accept(b.PlanTLS(ctx, state.TLSKeys))
		if _, f := e.vaultItem(rootItem); f[rootKeyField] == "" {
			t.Error("the root key was not stored")
		}
		if s := step(state.TLSPublish); s.Done != state.No || s.Waits {
			t.Fatalf("%+v", s)
		}
		accept(b.PlanTLS(ctx, state.TLSPublish))
		if s := step(state.TLSPublish); s.Done != state.Yes {
			t.Fatalf("%+v", s)
		}
	})

	sub("step 4: the CA, built here and copied in", func(t *testing.T) {
		p, err := b.PlanTLS(ctx, state.TLSCA)
		if a := actions(p); strings.Index(a, "Build ca's system") < 0 || strings.Index(a, "Build ca's system") > strings.Index(a, "Create the container") {
			t.Errorf("steps: %s", a)
		}
		out := accept(p, err)
		mustContain(t, out, "copying 3 of 3 packages", "stays off the tailnet")
		args := created("102")
		mustContain(t, args, `"--net0","name=eth0,bridge=certnet,ip=manual"`, `"--cmode","shell"`)
		if strings.Contains(args, "--net1") {
			t.Error("the CA got a second network card")
		}
		var ran []string
		for _, c := range e.ctExecs() {
			if c["name"] == "ca" {
				ran = append(ran, c["cmd"])
			}
		}
		all := strings.Join(ran, "\n")
		for _, no := range []string{"getent", "tailscale", "nixos-rebuild"} {
			if strings.Contains(all, no) {
				t.Errorf("ran %s in the CA's container:\n%s", no, all)
			}
		}
		_, f := e.vaultItem("ca-step-ca-keys")
		if got := readFile(t, filepath.Join(e.stub, "ctfs", "102", "var/lib/secrets/step-ca-keys.env")); got != intKeyField+"="+f[intKeyField]+"\n" {
			t.Error("the CA did not get its key")
		}
		if s := step(state.TLSCA); s.Done != state.Yes {
			t.Errorf("%+v", s)
		}
		// Updating it with nothing new copies nothing.
		mustContain(t, accept(b.PlanUpdate(ctx, "ca")), "the container already has everything")
	})

	sub("a node that needs a login says nothing about the CA", func(t *testing.T) {
		ct := filepath.Join(e.stub, "cts", "102.json")
		here := readFile(t, ct)
		writeFile(t, ct, strings.Replace(here, "pve1", "pve2", 1))
		defer writeFile(t, ct, here)
		t.Setenv("STUB_NEEDS_PASSWORD", "pve2")
		other := newBackend(b.repo).(*backend)
		snap, err := other.TLS(ctx)
		var ln *state.LoginNeeded
		if !errors.As(err, &ln) || ln.Node != "pve2" {
			t.Errorf("error: %v", err)
		}
		for _, s := range snap.Steps {
			if s.ID == state.TLSCA && s.Done != state.Unknown {
				t.Errorf("%+v", s)
			}
		}
	})

	sub("step 5: the domain, and fields of another branch", func(t *testing.T) {
		// Something else is missing: found out before the domain is saved.
		file, before := e.vaultItem("headscale-headscale")
		p, err := b.PlanTLS(ctx, state.TLSNames)
		if err != nil || p.Run == nil {
			t.Fatalf("plan: %+v %v", p, err)
		}
		if err := p.Run(ctx, &recProgress{}); err == nil || !strings.Contains(err.Error(), "NEWT_SECRET, so the secrets can't be sent and nothing was changed") {
			t.Fatalf("run with a secret missing: %v", err)
		}
		if f, _ := e.vaultItem("headscale-headscale"); f != file {
			t.Fatal("the domain was saved although it can't be sent")
		}
		newt, _ := e.vaultItem("headscale-newt")
		var nw e2eItem
		readJSONFile(t, newt, &nw)
		nw.Fields = append(nw.Fields, map[string]string{"name": "NEWT_SECRET", "type": "hidden", "value": e2eNewtSec})
		writeJSONFile(t, newt, nw)

		plain := readFile(t, file)
		var it e2eItem
		readJSONFile(t, file, &it)
		it.Fields = append(it.Fields, map[string]string{"name": "HEADSCALE_FROM_ANOTHER_BRANCH", "type": "hidden", "value": e2eOIDC})
		writeJSONFile(t, file, it)
		with := readFile(t, file)

		// Logged in: the plan already names the field and can't be accepted.
		p, err = b.PlanTLS(ctx, state.TLSNames)
		if err != nil || p.Run != nil || !strings.Contains(strings.Join(p.Blockers, " "), "HEADSCALE_FROM_ANOTHER_BRANCH") {
			t.Fatalf("plan: %q %v", p.Blockers, err)
		}
		// Not logged in: it says what it will check, and then does.
		b.Logout()
		p, err = b.PlanTLS(ctx, state.TLSNames)
		if err != nil || p.Run == nil || !strings.Contains(strings.Join(p.Warnings, " "), "this stops before anything is changed") {
			t.Fatalf("plan without a login: %+v %v", p, err)
		}
		login()
		env := filepath.Join(e.stub, "ctfs", "100", "var/lib/secrets/headscale.env")
		envBefore := readFile(t, env)
		if err := p.Run(ctx, &recProgress{}); err == nil || !strings.Contains(err.Error(), "HEADSCALE_FROM_ANOTHER_BRANCH") {
			t.Fatalf("run: %v", err)
		}
		if f, _ := e.vaultItem("headscale-headscale"); f != file || readFile(t, file) != with || readFile(t, env) != envBefore {
			t.Fatal("something was changed")
		}

		writeFile(t, file, plain)
		if s := step(state.TLSNames); s.Done != state.No {
			t.Errorf("%+v", s)
		}
		p, err = b.PlanTLS(ctx, state.TLSNames)
		if s := strings.Join(p.Warnings, " "); strings.Contains(s, "this stops before") {
			t.Errorf("still unsure after looking: %s", s)
		}
		accept(p, err)
		_, after := e.vaultItem("headscale-headscale")
		before[domainVar] = "c2"
		if !reflect.DeepEqual(after, before) {
			t.Error("the item has other fields or values than before, besides the domain")
		}
		mustContain(t, readFile(t, env), domainVar+"=c2\n", "HEADSCALE_SERVER_URL=https://hs.example.invalid\n")
		if s := step(state.TLSNames); s.Done != state.Yes {
			t.Errorf("%+v", s)
		}
	})

	sub("steps 6 and 7: a second network card, once, without a restart", func(t *testing.T) {
		id := state.TLSStepID(state.TLSServicePrefix + "music")
		if s := step(id); s.Done != state.No {
			t.Fatalf("%+v", s)
		}
		p, err := b.PlanTLS(ctx, id)
		if a := actions(p); !strings.Contains(a, "Add the certificate network") || strings.Contains(a, "Restart the container") {
			t.Errorf("steps: %s", a)
		}
		accept(p, err)
		mustContain(t, created("101"), `"--net1","name=eth1,bridge=certnet,ip=manual,mtu=1450"`)
		if _, err := os.Stat(filepath.Join(e.stub, "reboots.log")); err == nil {
			t.Error("the container was restarted")
		}
		if s := step(id); s.Done != state.Yes {
			t.Errorf("%+v", s)
		}
		// Again: the card is there.
		p, err = b.PlanUpdate(ctx, "music")
		if a := actions(p); strings.Contains(a, "Add the certificate network") {
			t.Errorf("steps the second time: %s", a)
		}
		accept(p, err)
		if n := strings.Count(created("101"), "--net1"); n != 1 {
			t.Errorf("%d network cards were added", n)
		}
		// A new service gets it when it is made.
		accept(b.PlanDeploy(ctx, []string{"immich"}, "pve1"))
		mustContain(t, created("103"), `"--net1","name=eth1,bridge=certnet`)
	})

	sub("a renamed service: the CA has to learn its new name", func(t *testing.T) {
		if _, _, err := b.SaveHost(ctx, "music", state.HostSettings{Tailnet: true, TailnetName: "tunes", WebPort: "4533"}, false); err != nil {
			t.Fatal(err)
		}
		if s := step(state.TLSCA); s.Done != state.No || !strings.Contains(s.Note, "tunes.c2") {
			t.Errorf("%+v", s)
		}
		accept(b.PlanTLS(ctx, state.TLSCA))
		if s := step(state.TLSCA); s.Done != state.Yes {
			t.Errorf("%+v", s)
		}
	})

	sub("renewing the intermediate: the CA gets key and certificate together", func(t *testing.T) {
		accept(b.PlanRenewIntermediate(ctx))
		if s := step(state.TLSCA); s.Done != state.No {
			t.Errorf("%+v", s)
		}
		// Only the key, for the certificate it still has, would stop it.
		p, err := b.PlanRotate(ctx, "ca")
		if err != nil || p.Run != nil || !strings.Contains(strings.Join(p.Blockers, " "), "Update ca instead") {
			t.Errorf("rotate: %+v %v", p, err)
		}
		// An ordinary update knows that the key has to come along.
		p, err = b.PlanUpdate(ctx, "ca")
		if p.NeedsRole != state.Viewer {
			t.Errorf("needs %q", p.NeedsRole)
		}
		accept(p, err)
		if s := step(state.TLSCA); s.Done != state.Yes {
			t.Errorf("%+v", s)
		}
		accept(b.PlanRotate(ctx, "ca"))
	})

	sub("a key that belongs to another certificate stops before anything", func(t *testing.T) {
		file, _ := e.vaultItem("ca-step-ca-keys")
		good := readFile(t, file)
		defer writeFile(t, file, good)
		_, root := e.vaultItem(rootItem)
		var it e2eItem
		readJSONFile(t, file, &it)
		it.Fields[0]["value"] = root[rootKeyField]
		writeJSONFile(t, file, it)
		sent := readFile(t, filepath.Join(e.stub, "ctfs", "102", "var/lib/secrets/step-ca-keys.env"))
		p, err := b.PlanRotate(ctx, "ca")
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Run(ctx, &recProgress{}); err == nil || !strings.Contains(err.Error(), "does not belong to certs/intermediate.pem") {
			t.Errorf("run: %v", err)
		}
		if readFile(t, filepath.Join(e.stub, "ctfs", "102", "var/lib/secrets/step-ca-keys.env")) != sent {
			t.Error("the wrong key was sent")
		}
	})

	b.Logout()
	drainCleanups()
	e.checkLeaks(e2eOIDC)
	if _, err := exec.LookPath("pass-cli"); err != nil {
		t.Error("the stubs were not on the PATH")
	}
}
