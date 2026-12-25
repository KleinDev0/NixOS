package main

// The backend as the full-screen UI drives it, in-process against the same
// stubs as the e2e test: nothing may reach the terminal, logins that would
// have to ask come back as LoginNeeded, Connect hands ssh the "terminal",
// and plans run through Progress and Frontend.Ask only.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/KleinDev0/NixOS/cli/state"
)

type recFrontend struct {
	mu      sync.Mutex
	whys    []string
	prompts []state.Prompt
	answer  func(state.Prompt) (string, error)
}

func (f *recFrontend) RunInTerminal(cmd *exec.Cmd, why string) error {
	f.mu.Lock()
	f.whys = append(f.whys, why)
	f.mu.Unlock()
	return cmd.Run()
}

func (f *recFrontend) Ask(ctx context.Context, q state.Prompt) (string, error) {
	f.mu.Lock()
	f.prompts = append(f.prompts, q)
	ans := f.answer
	f.mu.Unlock()
	if ans == nil {
		return "", state.ErrCancelled
	}
	return ans(q)
}

type recProgress struct {
	mu    sync.Mutex
	lines []string
	out   strings.Builder
}

func (p *recProgress) Step(s string) { p.add("STEP " + s) }
func (p *recProgress) Info(s string) { p.add("INFO " + s) }
func (p *recProgress) Warn(s string) { p.add("WARN " + s) }
func (p *recProgress) add(s string) {
	p.mu.Lock()
	p.lines = append(p.lines, s)
	p.mu.Unlock()
}
func (p *recProgress) Output() io.Writer { return &lockedWriter{p} }
func (p *recProgress) text() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Join(p.lines, "\n") + "\n" + p.out.String()
}

type lockedWriter struct{ p *recProgress }

func (w *lockedWriter) Write(b []byte) (int, error) {
	w.p.mu.Lock()
	defer w.p.mu.Unlock()
	return w.p.out.Write(b)
}

func testBackendInProcess(t *testing.T, e *env) {
	for _, kv := range e.env {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	t.Setenv("STUB_ALLOW_BATCH_MASTER", "1")
	t.Setenv("STUB_NEEDS_PASSWORD", "pve2")
	t.Setenv("NIXLXC_REPO", e.repo)

	// A fresh private dir under the test's runtime dir.
	drainCleanups()
	rt.mu.Lock()
	if rt.dir != "" {
		os.RemoveAll(rt.dir)
	}
	rt.dir = ""
	rt.mu.Unlock()

	// The "terminal": anything written to stdout or stderr is a failure.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = w, w
	var stray strings.Builder
	done := make(chan struct{})
	go func() { io.Copy(&stray, r); close(done) }()
	defer func() {
		os.Stdout, os.Stderr = oldOut, oldErr
		w.Close()
		<-done
		if stray.Len() > 0 {
			t.Errorf("bytes reached the terminal: %q", stray.String())
		}
		setUIOwnsTerminal(false)
	}()

	repo, err := findRepo()
	if err != nil {
		t.Fatal(err)
	}
	b := newBackend(repo)
	fe := &recFrontend{}
	b.Attach(fe)
	ctx := context.Background()

	inv, err := b.Inventory()
	if err != nil || len(inv.Hosts) != 3 || strings.Join(inv.NASApps, " ") != "immich navidrome" {
		t.Fatalf("inventory: %+v %v", inv, err)
	}
	st, err := b.Settings()
	if err != nil || st.NASPaths["navidrome"] != "/mnt/tank/media/music" || strings.Join(st.StaleOverrides, " ") != "NAS_PATH_OLDAPP" {
		t.Errorf("settings: %+v %v", st, err)
	}
	if fe2, err := b.SaveSettings(state.Settings{PVEHost: "root@x"}); err != nil || len(fe2) == 0 {
		t.Errorf("bad settings saved: %v %v", fe2, err)
	}

	// Reads in parallel. The entry node logs in with a key.
	var wg sync.WaitGroup
	var cs state.ClusterSnapshot
	var ns state.NASSnapshot
	var cerr, nerr error
	wg.Add(2)
	go func() { defer wg.Done(); cs, cerr = b.Cluster(ctx) }()
	go func() { defer wg.Done(); ns, nerr = b.NAS(ctx) }()
	wg.Wait()
	if cerr != nil || nerr != nil {
		t.Fatalf("reads: %v / %v", cerr, nerr)
	}
	if cs.EntryNode != "pve1" || len(cs.Hosts) != 3 {
		t.Errorf("cluster: %+v", cs)
	}
	for _, h := range cs.Hosts {
		if h.Name == "music" && (!h.Deployed || len(h.Mounts) != 1 || h.Mounts[0].Attached != state.Yes) {
			t.Errorf("music: %+v", h)
		}
	}
	// pve2 needs a password: reported per node, not as an error.
	var pve2 *state.NASNodeState
	for i, n := range ns.Apps[0].Nodes {
		if n.Node == "pve2" {
			pve2 = &ns.Apps[0].Nodes[i]
		}
	}
	if pve2 == nil || !pve2.NeedsLogin || pve2.Checked {
		t.Fatalf("pve2 before login: %+v", pve2)
	}
	if len(fe.whys) != 0 {
		t.Error("a read handed the terminal to ssh")
	}

	// Plans refuse to guess; with pve2 left out the plan still works.
	p, err := b.PlanNAS(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(p.Warnings, " "), "pve2 is left out because it needs a login first") {
		t.Errorf("plan warnings: %q", p.Warnings)
	}

	// Connect: ssh gets the terminal, with a sentence saying who asks what.
	if err := b.Connect(ctx, "pve2"); err != nil {
		t.Fatal(err)
	}
	if len(fe.whys) != 1 || !strings.Contains(fe.whys[0], "root's password on pve2") || !strings.Contains(fe.whys[0], "authorized_keys") {
		t.Errorf("why: %q", fe.whys)
	}
	ns, err = b.NAS(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range ns.Apps {
		for _, n := range a.Nodes {
			if !n.Checked || !n.Mounted || !n.SourceMatches || n.Unit != state.UnitCurrent || n.Marker != state.Yes {
				t.Errorf("%s on %s after login: %+v", a.Name, n.Node, n)
			}
		}
		if a.Exported != state.Yes {
			t.Errorf("%s not exported: %+v", a.Name, a)
		}
	}

	// A marker plan runs through Progress only.
	os.Remove(filepath.Join(e.stub, "nasfs", "mnt/tank/data/immich", ".nas"))
	p, err = b.PlanNAS(ctx, []string{"immich"})
	if err != nil || p.Run == nil || len(p.Steps) != 1 || p.Steps[0].Action != "Create the .nas marker" {
		t.Fatalf("marker plan: %+v %v", p, err)
	}
	prog := &recProgress{}
	if err := p.Run(ctx, prog); err != nil {
		t.Fatalf("marker run: %v\n%s", err, prog.text())
	}
	if !strings.Contains(prog.text(), "Created the .nas marker") {
		t.Errorf("progress: %s", prog.text())
	}
	if p, err := b.PlanNAS(ctx, nil); err != nil || p.Run != nil || len(p.Steps) != 0 {
		t.Errorf("after marker: %+v %v", p, err)
	}

	// Tailnet, and a join plan that has nothing to do.
	if ts, err := b.Tailnet(ctx, "music"); err != nil || ts.Joined != state.Yes {
		t.Errorf("tailnet: %+v %v", ts, err)
	}
	if p, err := b.PlanJoin(ctx, "music", false); err != nil || p.Run != nil {
		t.Errorf("join plan: %+v %v", p, err)
	}

	// Secrets: inventory without a session, then a viewer audit.
	inv2, err := b.SecretsInventory()
	if err != nil || len(inv2) != 4 || inv2[0].State != state.ItemUnchecked {
		t.Errorf("secrets inventory: %+v %v", inv2, err)
	}
	if _, err := b.AuditSecrets(ctx); err == nil {
		t.Error("audit without a session")
	}
	if _, err := b.SaveSecret(ctx, state.SecretWrite{Vault: "PassCLI", Item: "admin-ssh"}); err == nil {
		t.Error("secret saved without a session")
	}
	if h := b.TokenHelp(state.Viewer); !strings.Contains(h, "--role viewer") || !strings.Contains(h, "editor") {
		t.Errorf("token help: %s", h)
	}
	if err := b.Login(ctx, state.Viewer, e2eViewer); err != nil {
		t.Fatal(err)
	}
	audits, err := b.AuditSecrets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range audits {
		if a.State == state.ItemUnchecked {
			t.Errorf("%s unchecked", a.Item)
		}
	}

	// Rotate with the viewer session.
	p, err = b.PlanRotate(ctx, "music")
	if err != nil || p.Run == nil || p.NeedsRole != state.Viewer {
		t.Fatalf("rotate plan: %+v %v", p, err)
	}
	prog = &recProgress{}
	if err := p.Run(ctx, prog); err != nil {
		t.Fatalf("rotate: %v\n%s", err, prog.text())
	}

	// A write needs a login that can write; a generated value replaces the item.
	gen := state.SecretWrite{Vault: "PassCLI", Item: "music-navidrome",
		Fields: map[string]state.FieldInput{"ND_PASSWORDENCRYPTIONKEY": {Generate: true}}}
	if _, err := b.SaveSecret(ctx, gen); err == nil {
		t.Error("saved with a viewer session")
	}
	// A viewer token given as an editor one: the write is refused, nothing
	// changes, and the session no longer counts as one that can write.
	if err := b.Login(ctx, state.Editor, e2eViewer); err != nil {
		t.Fatal(err)
	}
	if _, err := b.SaveSecret(ctx, gen); !errors.Is(err, errCreateFailed) || b.Session() != state.Viewer {
		t.Errorf("save with a mislabelled token: %v, session %q", err, b.Session())
	}
	if err := b.Login(ctx, state.Editor, e2eEditor); err != nil {
		t.Fatal(err)
	}
	if ia, err := b.SaveSecret(ctx, gen); err != nil || ia.State != state.ItemOK {
		t.Fatalf("save: %+v %v", ia, err)
	}
	// An item is filled in one field at a time: each is stored on its own,
	// and the ones before it are kept.
	files, _ := filepath.Glob(filepath.Join(e.stub, "vault", "*.json"))
	saved := map[string]string{}
	for _, f := range files {
		if s := readFile(t, f); strings.Contains(s, `"headscale-newt"`) {
			saved[f] = s
			os.Remove(f)
		}
	}
	for i, n := range []string{"NEWT_ID", "PANGOLIN_ENDPOINT", "NEWT_SECRET"} {
		ia, err := b.SaveSecret(ctx, state.SecretWrite{Vault: "PassCLI", Item: "headscale-newt",
			Fields: map[string]state.FieldInput{n: {Value: "dummy-" + n}}})
		if err != nil {
			t.Fatalf("saving %s: %v", n, err)
		}
		have := 0
		for _, f := range ia.Fields {
			if f.State == state.FieldOK {
				have++
			}
		}
		if have != i+1 {
			t.Errorf("after %s: %+v", n, ia)
		}
		// A fresh audit agrees with what saving returned.
		as, err := b.AuditSecrets(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range as {
			if a.Item == "headscale-newt" && (a.State != ia.State || len(a.Issues) != len(ia.Issues) || len(a.Notes) != 0) {
				t.Errorf("after %s: audit %+v, saved %+v", n, a, ia)
			}
		}
	}
	files, _ = filepath.Glob(filepath.Join(e.stub, "vault", "*.json"))
	for _, f := range files {
		if strings.Contains(readFile(t, f), `"headscale-newt"`) {
			os.Remove(f)
		}
	}
	for f, s := range saved {
		writeFile(t, f, s)
	}
	b.Logout()
	if b.Session() != state.NoRole {
		t.Error("still logged in")
	}

	// A cancelled run says so.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	p, err = b.PlanJoin(ctx, "music", true)
	if err != nil || p.Run == nil {
		t.Fatalf("join plan: %+v %v", p, err)
	}
	if err := p.Run(cctx, &recProgress{}); !errors.Is(err, state.ErrCancelled) {
		t.Errorf("cancelled run: %v", err)
	}

	drainCleanups()
	rt.mu.Lock()
	os.RemoveAll(rt.dir)
	rt.dir = ""
	rt.mu.Unlock()
	if ents, _ := os.ReadDir(filepath.Join(e.stub, "masters")); len(ents) > 0 {
		t.Errorf("SSH control master still open for %v", ents)
	}
	if ents, _ := os.ReadDir(e.runBase); len(ents) > 0 {
		t.Errorf("private dir left behind: %v", ents)
	}
}

// testBackendAPI: with an API token in the settings, the cluster view comes
// from the Proxmox API alone. The SSH stub would demand a password from the
// entry node (a LoginNeeded), and is not called at all. The fake API answers
// with what the stub's pvesh prints, wrapped as the API wraps it, so the
// JSON shape is the one SSH reads.
func testBackendAPI(t *testing.T, e *env) {
	for _, kv := range e.env {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	t.Setenv("STUB_ALLOW_BATCH_MASTER", "1")
	t.Setenv("STUB_NEEDS_PASSWORD", "pve1")
	t.Setenv("NIXLXC_REPO", e.repo)
	drainCleanups()

	var mu sync.Mutex
	requests := 0
	var srvFP string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		if r.Header.Get("Authorization") != "PVEAPIToken="+e2eAPITokenID+"="+e2eAPISecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var args []string
		switch p := strings.TrimPrefix(r.URL.Path, "/api2/json"); {
		case p == "/access/permissions":
			fmt.Fprint(w, `{"data":{"/vms":{"VM.Audit":1}}}`)
			return
		case p == "/cluster/resources" && r.URL.Query().Get("type") == "vm":
			args = []string{"get", p, "--type", "vm", "--output-format", "json"}
		case p == "/nodes" || strings.HasSuffix(p, "/config"):
			args = []string{"get", p, "--output-format", "json"}
		default:
			w.WriteHeader(http.StatusForbidden)
			return
		}
		out, err := exec.Command("pvesh", args...).Output()
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if args[1] == "/nodes" { // the API also lists each node's certificate fingerprint
			var nodes []map[string]any
			json.Unmarshal(out, &nodes)
			for _, n := range nodes {
				if n["node"] == "pve1" {
					n["ssl_fingerprint"] = srvFP
				}
			}
			out, _ = json.Marshal(nodes)
		}
		fmt.Fprintf(w, `{"data":%s}`, out)
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // the refused handshakes are expected
	srv.StartTLS()
	defer srv.Close()
	srvFP = certFingerprint(srv.Certificate().Raw)

	cfgPath := filepath.Join(filepath.Dir(e.repo), "config", "nixlxc", "config")
	orig := readFile(t, cfgPath)
	defer os.WriteFile(cfgPath, []byte(orig), 0o600)
	writeCfg := func(pin string) {
		writeFile(t, cfgPath, orig+"PVE_API_URL="+srv.URL+"\nPVE_API_TOKEN_ID="+e2eAPITokenID+"\nPVE_API_TOKEN_SECRET="+e2eAPISecret+"\nPVE_API_FINGERPRINT="+pin+"\n")
	}
	writeCfg(srvFP)
	sshCalls := func() int {
		n := 0
		for _, l := range strings.Split(readFile(t, filepath.Join(e.stub, "argv.log")), "\n") {
			if strings.Contains(l, `"prog":"ssh"`) {
				n++
			}
		}
		return n
	}

	repo, err := findRepo()
	if err != nil {
		t.Fatal(err)
	}
	b := newBackend(repo)
	fe := &recFrontend{}
	b.Attach(fe)
	defer setUIOwnsTerminal(false)
	ctx := context.Background()

	before := sshCalls()
	cs, err := b.Cluster(ctx)
	if err != nil {
		t.Fatalf("cluster over the API: %v", err)
	}
	if n := sshCalls() - before; n != 0 {
		t.Errorf("the API read ran ssh %d time(s)", n)
	}
	if cs.Transport != state.TransportAPI || cs.EntryNode != "pve1" || len(cs.Hosts) != 3 || len(cs.Nodes) != 3 || cs.TransportNote != "" {
		t.Errorf("snapshot: %+v", cs)
	}
	for _, h := range cs.Hosts {
		if h.Name == "headscale" && (!h.Deployed || h.VMID != "100" || h.Node != "pve2") {
			t.Errorf("headscale: %+v", h)
		}
	}
	// Everything else still uses SSH, which here needs a login.
	var ln *state.LoginNeeded
	if _, err := b.Tailnet(ctx, "headscale"); !errors.As(err, &ln) {
		t.Errorf("tailnet should still need the SSH login: %v", err)
	}
	if len(fe.whys) != 0 {
		t.Error("a read handed the terminal to ssh")
	}
	// The settings say a token is set, and never carry its secret.
	st, err := b.Settings()
	if err != nil || !st.APITokenSet || st.APITokenID != e2eAPITokenID || st.APIFingerprint != srvFP {
		t.Errorf("settings: %+v %v", st, err)
	}
	if strings.Contains(fmt.Sprintf("%#v", st), e2eAPISecret) || strings.Contains(fmt.Sprintf("%#v", cs), e2eAPISecret) {
		t.Error("the API secret is in the settings or the snapshot")
	}

	// A certificate that isn't the pinned one: a loud error, no request, no
	// fallback to SSH, and the snapshot says it was the API.
	writeCfg(strings.Repeat("AB:", 31) + "AB")
	mu.Lock()
	reqBefore := requests
	mu.Unlock()
	before = sshCalls()
	cs, err = b.Cluster(ctx)
	var ae *state.APIError
	if !errors.As(err, &ae) || ae.Kind != state.APIFingerprintMismatch || cs.Transport != state.TransportAPI || !strings.Contains(cs.TransportNote, "does NOT match the pinned fingerprint") {
		t.Errorf("mismatch: %+v %v", cs, err)
	}
	mu.Lock()
	if requests != reqBefore {
		t.Error("a request reached the server despite the mismatch")
	}
	mu.Unlock()
	if sshCalls() != before {
		t.Error("a failed API read fell back to SSH")
	}

	// The in-process part is done: close what it opened.
	drainCleanups()
	rt.mu.Lock()
	os.RemoveAll(rt.dir)
	rt.dir = ""
	rt.mu.Unlock()

	// Line mode: nixlxc status reads through the API too.
	writeCfg(srvFP)
	before = sshCalls()
	s := e.start([]string{"STUB_NEEDS_PASSWORD=pve1"}, "status")
	if c := s.wait(); c != 0 {
		t.Fatalf("status over the API: exit %d\n%s", c, s.output())
	}
	mustContain(t, s.output(), "Read through the Proxmox API", "pve1 (online, entry)", "pve3 (OFFLINE)")
	if sshCalls() != before {
		t.Error("nixlxc status ran ssh with the API configured")
	}
	e.afterRun(s)
	// ... and says what to do when the token is rejected.
	writeFile(t, cfgPath, orig+"PVE_API_URL="+srv.URL+"\nPVE_API_TOKEN_ID=nixlxc@pve!other\nPVE_API_TOKEN_SECRET="+e2eAPISecret+"\nPVE_API_FINGERPRINT="+srvFP+"\n")
	s = e.start(nil, "status")
	if c := s.wait(); c != 1 {
		t.Errorf("rejected token: exit %d\n%s", c, s.output())
	}
	mustContain(t, strings.Join(strings.Fields(s.output()), " "), "rejected the token nixlxc@pve!other", "does not fall back to SSH", "nixlxc help api")
	e.afterRun(s)

	drainCleanups()
	rt.mu.Lock()
	os.RemoveAll(rt.dir)
	rt.dir = ""
	rt.mu.Unlock()
}
