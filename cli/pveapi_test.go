package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KleinDev0/NixOS/cli/state"
)

const (
	testTokenID = "nixlxc@pve!dashboard"
	testSecret  = "0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0"
	// A well-formed fingerprint that no test server has.
	otherFP = "00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF"
)

// fakePVE: an httptest TLS server answering the endpoints nixlxc reads,
// with the token checked like Proxmox would.
type fakePVE struct {
	srv *httptest.Server
	fp  string

	mu       sync.Mutex
	requests int
	auths    []string

	// Overrides, per path ("" = normal answer).
	status map[string]int
	perms  string
	delay  time.Duration
}

func newFakePVE(t *testing.T) *fakePVE {
	f := &fakePVE{status: map[string]int{}, perms: `{"/vms":{"VM.Audit":1}}`}
	f.srv = httptest.NewUnstartedServer(http.HandlerFunc(f.serve))
	f.srv.Config.ErrorLog = log.New(io.Discard, "", 0) // refused handshakes are the point
	f.srv.StartTLS()
	t.Cleanup(f.srv.Close)
	f.fp = certFingerprint(f.srv.Certificate().Raw)
	return f
}

func (f *fakePVE) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests++
	f.auths = append(f.auths, r.Header.Get("Authorization"))
	st, delay, perms := f.status[r.URL.Path], f.delay, f.perms
	f.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	if r.Header.Get("Authorization") != "PVEAPIToken="+testTokenID+"="+testSecret {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if st != 0 {
		w.WriteHeader(st)
		return
	}
	data := ""
	switch {
	case r.URL.Path == "/api2/json/cluster/resources" && r.URL.Query().Get("type") == "vm":
		data = `[{"id":"qemu/900","type":"qemu","vmid":900,"name":"music","node":"pve2","status":"running"},
			{"id":"lxc/101","type":"lxc","vmid":101,"name":"music","node":"pve1","status":"running","maxmem":1073741824}]`
	case r.URL.Path == "/api2/json/nodes":
		data = fmt.Sprintf(`[{"node":"pve2","status":"online","ssl_fingerprint":%q},{"node":"pve1","status":"online","ssl_fingerprint":%q},{"node":"pve3","status":"offline"}]`, otherFP, f.fp)
	case r.URL.Path == "/api2/json/nodes/pve1/lxc/101/config":
		data = `{"hostname":"music","mp0":"/mnt/nas/navidrome,mp=/music,ro=1","digest":"abc"}`
	case r.URL.Path == "/api2/json/access/permissions":
		data = perms
	case r.URL.Path == "/api2/json/cluster/status":
		w.WriteHeader(http.StatusForbidden)
		return
	default:
		w.WriteHeader(http.StatusNotImplemented)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"data":%s}`, data)
}

func (f *fakePVE) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

func (f *fakePVE) cfg(pin string) *Config {
	return &Config{PVEHost: "pve-entry", NFSOptions: defaultNFSOptions, APIURL: f.srv.URL,
		APITokenID: testTokenID, APITokenSecret: testSecret, APIFingerprint: pin}
}

func mustAPI(t *testing.T, c *Config) *pveAPI {
	t.Helper()
	if err := c.validate(); err != nil {
		t.Fatalf("config: %v", err)
	}
	a, err := newPVEAPI(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	return a
}

func apiErr(t *testing.T, err error, kind state.APIErrorKind) *state.APIError {
	t.Helper()
	var ae *state.APIError
	if !errors.As(err, &ae) {
		t.Fatalf("want an *state.APIError, got %T %v", err, err)
	}
	if ae.Kind != kind {
		t.Errorf("kind %d, want %d: %s", ae.Kind, kind, ae.Reason)
	}
	if strings.Contains(ae.Reason, testSecret) {
		t.Errorf("the secret is in the message: %s", ae.Reason)
	}
	if !strings.HasSuffix(ae.Reason, ".") || len(ae.Reason) < 60 {
		t.Errorf("not a plain explanation: %q", ae.Reason)
	}
	return ae
}

func TestAPIEndpointsPinned(t *testing.T) {
	f := newFakePVE(t)
	a := mustAPI(t, f.cfg(f.fp))
	ctx := context.Background()

	res, err := a.resourcesJSON(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ix, err := parseResources(res)
	if err != nil {
		t.Fatal(err)
	}
	if ct, ok, err := ix.Find("music"); err != nil || !ok || ct.VMID != "101" || ct.Node != "pve1" || ct.Status != "running" {
		t.Errorf("resources: %+v %v %v", ct, ok, err)
	}
	nd, err := a.nodesJSON(ctx)
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := parseNodes(nd)
	if err != nil || !reflect.DeepEqual(nodes, []Node{{"pve1", true}, {"pve2", true}, {"pve3", false}}) {
		t.Errorf("nodes: %+v %v", nodes, err)
	}
	cc, err := a.ctConfigJSON(ctx, "pve1", "101")
	if err != nil {
		t.Fatal(err)
	}
	if m, err := parseCTMounts(cc); err != nil || !reflect.DeepEqual(m, []string{"/mnt/nas/navidrome"}) {
		t.Errorf("mounts: %v %v", m, err)
	}
	if _, err := a.ctConfigJSON(ctx, "pve1;x", "101"); err == nil {
		t.Error("invalid node name accepted")
	}
	if note, err := a.checkPrivileges(ctx); err != nil || note != "" {
		t.Errorf("privileges: %q %v", note, err)
	}
	// The entry node is the one whose certificate this connection had.
	if e, note := a.entryNode(ctx, nd, "pve-entry", nodes); e != "pve1" || note != "" {
		t.Errorf("entry: %q %q", e, note)
	}
	for _, h := range f.auths {
		if h != "PVEAPIToken="+testTokenID+"="+testSecret {
			t.Errorf("Authorization header %q", h)
		}
	}
}

func TestAPIEntryNodeFallbacks(t *testing.T) {
	f := newFakePVE(t)
	a := mustAPI(t, f.cfg(f.fp))
	nodes := []Node{{"pve1", true}, {"pve2", true}}
	noFP := []byte(`[{"node":"pve1","status":"online"},{"node":"pve2","status":"online"}]`)
	a.seenFP = f.fp
	// No fingerprint matches, /cluster/status is forbidden: PVE_HOST if it
	// is a node name, else nothing, with a note.
	if e, _ := a.entryNode(context.Background(), noFP, "pve2", nodes); e != "pve2" {
		t.Errorf("entry by name: %q", e)
	}
	if e, note := a.entryNode(context.Background(), noFP, "192.0.2.10", nodes); e != "" || !strings.Contains(note, "no node is marked as the entry node") {
		t.Errorf("unknown entry: %q %q", e, note)
	}
}

func TestAPIPinMismatchSendsNothing(t *testing.T) {
	f := newFakePVE(t)
	a := mustAPI(t, f.cfg(otherFP))
	_, err := a.nodesJSON(context.Background())
	ae := apiErr(t, err, state.APIFingerprintMismatch)
	mustContain(t, ae.Reason, "WARNING", "does NOT match the pinned fingerprint", otherFP, f.fp, "reissued", "intercepting", "Check on the node itself before pinning")
	if n := f.count(); n != 0 {
		t.Errorf("the server got %d request(s) despite the mismatch", n)
	}
}

func TestAPISystemCAs(t *testing.T) {
	f := newFakePVE(t)
	// The system pool doesn't know the test CA: refused before any request.
	a := mustAPI(t, f.cfg(""))
	_, err := a.nodesJSON(context.Background())
	ae := apiErr(t, err, state.APIUntrusted)
	mustContain(t, ae.Reason, "not signed by a certificate authority this machine trusts", "pin it")
	if n := f.count(); n != 0 {
		t.Errorf("the server got %d request(s) from an unverified connection", n)
	}
	// A CA this machine trusts (here: the test CA) is enough without a pin.
	pool := x509.NewCertPool()
	pool.AddCert(f.srv.Certificate())
	apiTestRoots = pool
	defer func() { apiTestRoots = nil }()
	a = mustAPI(t, f.cfg(""))
	if _, err := a.nodesJSON(context.Background()); err != nil {
		t.Fatalf("system CA path: %v", err)
	}
	// ... but only for the name in the address: a trusted certificate for
	// another name (pve1.example.invalid, reached at 127.0.0.1) is refused.
	g := newFakePVE(t)
	der, key := selfSigned(t, "pve1.example.invalid")
	g.srv.Close()
	g.srv = httptest.NewUnstartedServer(http.HandlerFunc(g.serve))
	g.srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	g.srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	g.srv.StartTLS()
	defer g.srv.Close()
	leaf, _ := x509.ParseCertificate(der)
	pool.AddCert(leaf)
	a = mustAPI(t, g.cfg(""))
	_, err = a.nodesJSON(context.Background())
	ae = apiErr(t, err, state.APIUntrusted)
	mustContain(t, ae.Reason, "not valid for that name")
	if g.count() != 0 {
		t.Error("a request went to a server with the wrong name")
	}
}

// selfSigned: a certificate for name only (no IP addresses).
func selfSigned(t *testing.T, name string) ([]byte, *ecdsa.PrivateKey) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return der, key
}

func TestAPIStatusMapping(t *testing.T) {
	f := newFakePVE(t)
	ctx := context.Background()

	// A wrong (or expired) token.
	c := f.cfg(f.fp)
	c.APITokenSecret = "11111111-2222-3333-4444-555555555555"
	a := mustAPI(t, c)
	_, err := a.nodesJSON(ctx)
	ae := apiErr(t, err, state.APIUnauthorized)
	mustContain(t, ae.Reason, "rejected the token "+testTokenID, "expired", "create a new one")
	if strings.Contains(ae.Reason, "11111111-2222") {
		t.Error("the secret is in the message")
	}

	// A missing privilege.
	a = mustAPI(t, f.cfg(f.fp))
	f.status["/api2/json/nodes/pve1/lxc/101/config"] = http.StatusForbidden
	_, err = a.ctConfigJSON(ctx, "pve1", "101")
	ae = apiErr(t, err, state.APIForbidden)
	mustContain(t, ae.Reason, "not allowed to read /nodes/pve1/lxc/101/config", "VM.Audit on /vms", "both the user and the token")

	// No VM.Audit anywhere: refused, because every host would look undeployed.
	f.perms = `{}`
	_, err = a.checkPrivileges(ctx)
	ae = apiErr(t, err, state.APIForbidden)
	mustContain(t, ae.Reason, "no VM.Audit privilege on /vms", "every host would look undeployed")
	// VM.Audit on single guests only: works, with a note.
	f.perms = `{"/vms/101":{"VM.Audit":1}}`
	if note, err := a.checkPrivileges(ctx); err != nil || !strings.Contains(note, "may only see 1 single guests") {
		t.Errorf("partial privileges: %q %v", note, err)
	}
	f.perms = `{"/vms":{"VM.Audit":1}}`

	// Some other error status.
	f.status["/api2/json/nodes"] = http.StatusInternalServerError
	_, err = a.nodesJSON(ctx)
	apiErr(t, err, state.APIFailed)
	delete(f.status, "/api2/json/nodes")

	// Too slow.
	old := apiTimeout
	apiTimeout = 200 * time.Millisecond
	a = mustAPI(t, f.cfg(f.fp))
	apiTimeout = old
	f.setDelay(time.Second)
	_, err = a.nodesJSON(ctx)
	ae = apiErr(t, err, state.APIUnreachable)
	mustContain(t, ae.Reason, "did not answer in time")
	f.setDelay(0) // the timed-out request may still be in the handler

	// Nobody there.
	c = f.cfg(f.fp)
	f.srv.Close()
	a = mustAPI(t, c)
	_, err = a.nodesJSON(ctx)
	ae = apiErr(t, err, state.APIUnreachable)
	mustContain(t, ae.Reason, "Can't connect to the Proxmox API at "+c.APIURL)

	// A cancelled read is a cancellation, not a failure.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := a.nodesJSON(cctx); !errors.Is(err, state.ErrCancelled) {
		t.Errorf("cancelled: %v", err)
	}
}

func TestAPIConfigKeys(t *testing.T) {
	good := "PVE_HOST=pve1\nPVE_API_URL=https://192.0.2.10:8006\nPVE_API_TOKEN_ID=" + testTokenID +
		"\nPVE_API_TOKEN_SECRET=" + testSecret + "\nPVE_API_FINGERPRINT=" + otherFP + "\n"
	c, err := parseConfig(strings.NewReader(good))
	if err != nil {
		t.Fatal(err)
	}
	if !c.apiConfigured() || c.apiURL() != "https://192.0.2.10:8006" || string(c.APITokenSecret) != testSecret {
		t.Errorf("config: %+v", c)
	}
	c2, err := parseConfig(strings.NewReader(string(c.render())))
	if err != nil || !reflect.DeepEqual(c2, c) {
		t.Errorf("round trip: %v", err)
	}
	// The secret never shows when the config is printed or displayed.
	for _, s := range []string{fmt.Sprintf("%v", c), fmt.Sprintf("%+v", c), fmt.Sprintf("%#v", *c), fmt.Sprintf("%s %q", c.APITokenSecret, c.APITokenSecret), c.renderForDisplay()} {
		if strings.Contains(s, testSecret) {
			t.Errorf("secret printed: %s", s)
		}
	}
	mustContain(t, c.renderForDisplay(), "PVE_API_TOKEN_SECRET=(hidden, stored)")
	// No API keys: nothing written, the default address.
	plain := &Config{PVEHost: "pve1", NFSOptions: defaultNFSOptions}
	if strings.Contains(string(plain.render()), "PVE_API") || plain.apiURL() != "https://pve1:8006" || plain.apiConfigured() {
		t.Errorf("plain config: %s", plain.render())
	}
	for name, bad := range map[string]string{
		"http":              "PVE_API_URL=http://192.0.2.10:8006\n",
		"path":              "PVE_API_URL=https://192.0.2.10:8006/api2/json\n",
		"user":              "PVE_API_URL=https://root@192.0.2.10:8006\n",
		"port":              "PVE_API_URL=https://192.0.2.10:99999\n",
		"not normalized":    "PVE_API_URL=https://192.0.2.10\n",
		"query":             "PVE_API_URL=https://192.0.2.10:8006?x=1\n",
		"id without secret": "PVE_API_TOKEN_ID=" + testTokenID + "\n",
		"secret without id": "PVE_API_TOKEN_SECRET=" + testSecret + "\n",
		"id without token":  "PVE_API_TOKEN_ID=nixlxc@pve\nPVE_API_TOKEN_SECRET=" + testSecret + "\n",
		"id with =":         "PVE_API_TOKEN_ID=a=b@pve!x1\nPVE_API_TOKEN_SECRET=" + testSecret + "\n",
		"secret not uuid":   "PVE_API_TOKEN_ID=" + testTokenID + "\nPVE_API_TOKEN_SECRET=hunter2\n",
		"fp short":          "PVE_API_FINGERPRINT=AA:BB\n",
		"fp lowercase":      "PVE_API_FINGERPRINT=" + strings.ToLower(otherFP) + "\n",
		"dup":               "PVE_API_URL=https://192.0.2.10:8006\nPVE_API_URL=https://192.0.2.10:8006\n",
	} {
		_, err := parseConfig(strings.NewReader(bad))
		if err == nil {
			t.Errorf("%s: expected an error", name)
		} else if strings.Contains(err.Error(), testSecret) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: value in the error: %v", name, err)
		}
	}
	for in, want := range map[string]string{
		"https://pve1.example.invalid:8006/#v1:0:18:4": "https://pve1.example.invalid:8006",
		"https://192.0.2.10":                           "https://192.0.2.10:8006",
		"https://[2001:db8::1]:8443/":                  "https://[2001:db8::1]:8443",
	} {
		if got, ok := normalizeAPIURL(in); !ok || got != want {
			t.Errorf("normalizeAPIURL(%q) = %q %v", in, got, ok)
		}
	}
	for _, in := range []string{otherFP, strings.ReplaceAll(strings.ToLower(otherFP), ":", ""), "sha256 Fingerprint=" + otherFP, "SHA256 Fingerprint=" + otherFP} {
		if got, ok := normalizeFingerprint(in); !ok || got != otherFP {
			t.Errorf("normalizeFingerprint(%q) = %q %v", in, got, ok)
		}
	}
}

func TestAPISettingsRoundTrip(t *testing.T) {
	apps := []string{"immich"}
	c := &Config{PVEHost: "pve1", NFSOptions: defaultNFSOptions, APITokenID: testTokenID, APITokenSecret: testSecret, APIFingerprint: otherFP}
	s := settingsFromConfig("/x/config", true, c, apps)
	if s.APITokenID != testTokenID || !s.APITokenSet || s.APITokenSecret != "" || s.APIFingerprint != otherFP ||
		s.APIURL != "" || s.APIURLDefault != "https://pve1:8006" {
		t.Errorf("settings: %+v", s)
	}
	if strings.Contains(fmt.Sprintf("%#v", s), testSecret) {
		t.Error("the secret is in state.Settings")
	}
	// Saving unchanged keeps the stored secret.
	got, errs := configFromSettings(s, c, apps)
	if len(errs) > 0 || !reflect.DeepEqual(got, c) {
		t.Errorf("round trip: %+v %v", got, errs)
	}
	// The default address shown is not stored; a typed one is, normalized.
	s.APIURL = s.APIURLDefault
	if got, errs = configFromSettings(s, c, apps); len(errs) > 0 || got.APIURL != "" {
		t.Errorf("default URL stored: %+v %v", got.APIURL, errs)
	}
	s.APIURL = "https://192.0.2.10"
	if got, errs = configFromSettings(s, c, apps); len(errs) > 0 || got.APIURL != "https://192.0.2.10:8006" {
		t.Errorf("URL: %q %v", got.APIURL, errs)
	}
	s.APIURL = ""
	// A new secret replaces the old one.
	s2 := s
	s2.APITokenSecret = " 11111111-2222-3333-4444-555555555555 "
	if got, errs = configFromSettings(s2, c, apps); len(errs) > 0 || got.APITokenSecret != "11111111-2222-3333-4444-555555555555" {
		t.Errorf("new secret: %v", errs)
	}
	// A different token ID needs its own secret.
	s2 = s
	s2.APITokenID = "nixlxc@pve!other"
	_, errs = configFromSettings(s2, c, apps)
	if len(errs) != 1 || errs[0].Field != state.FieldAPITokenSecret {
		t.Errorf("ID change without secret: %+v", errs)
	}
	// A malformed secret is refused without being echoed.
	s2 = s
	s2.APITokenSecret = "not-a-uuid-but-maybe-a-real-secret"
	_, errs = configFromSettings(s2, c, apps)
	if len(errs) != 1 || errs[0].Field != state.FieldAPITokenSecret || strings.Contains(errs[0].Message, "maybe-a-real") {
		t.Errorf("bad secret: %+v", errs)
	}
	// Bad ID, URL and fingerprint each name their field.
	s2 = s
	s2.APITokenID, s2.APIURL, s2.APIFingerprint = "nixlxc", "http://pve1", "AA:BB"
	_, errs = configFromSettings(s2, c, apps)
	fields := map[string]bool{}
	for _, e := range errs {
		fields[e.Field] = true
		if !strings.HasSuffix(e.Message, ".") {
			t.Errorf("not a sentence: %q", e.Message)
		}
	}
	for _, f := range []string{state.FieldAPITokenID, state.FieldAPIURL, state.FieldAPIFingerprint} {
		if !fields[f] {
			t.Errorf("no error for %s: %+v", f, errs)
		}
	}
	// Clearing removes ID and secret; the fingerprint stays.
	s2 = s
	s2.APITokenClear = true
	if got, errs = configFromSettings(s2, c, apps); len(errs) > 0 || got.APITokenID != "" || got.APITokenSecret != "" || got.apiConfigured() || got.APIFingerprint != otherFP {
		t.Errorf("clear: %+v %v", got, errs)
	}
	// A fingerprint as openssl prints it is normalized.
	s2 = s
	s2.APIFingerprint = "sha256 Fingerprint=" + strings.ToLower(otherFP)
	if got, errs = configFromSettings(s2, c, apps); len(errs) > 0 || got.APIFingerprint != otherFP {
		t.Errorf("fingerprint: %q %v", got.APIFingerprint, errs)
	}
}

func TestProbeAPI(t *testing.T) {
	f := newFakePVE(t)
	ctx := context.Background()

	// Self-signed, nothing pinned: the fingerprint is shown, the token kept back.
	p := probeAPI(ctx, f.cfg(""))
	if p.Fingerprint != f.fp || p.Pinned || p.SystemTrusted || p.TokenChecked || !strings.Contains(p.Problem, "the token was not sent") {
		t.Errorf("untrusted probe: %+v", p)
	}
	if p.NotAfter.IsZero() {
		t.Errorf("no certificate details: %+v", p)
	}
	// Pinned, but a different certificate.
	p = probeAPI(ctx, f.cfg(otherFP))
	if p.Fingerprint != f.fp || p.Pinned || p.TokenChecked || !strings.Contains(p.Problem, "does NOT match") {
		t.Errorf("mismatch probe: %+v", p)
	}
	if n := f.count(); n != 0 {
		t.Errorf("%d request(s) before the certificate was trusted", n)
	}
	// Pinned and matching: the token is checked.
	p = probeAPI(ctx, f.cfg(f.fp))
	if !p.Pinned || !p.TokenChecked || !p.TokenOK || p.Problem != "" {
		t.Errorf("good probe: %+v", p)
	}
	// A rejected token says so.
	c := f.cfg(f.fp)
	c.APITokenSecret = "11111111-2222-3333-4444-555555555555"
	p = probeAPI(ctx, c)
	if !p.TokenChecked || p.TokenOK || !strings.Contains(p.Problem, "rejected the token") {
		t.Errorf("rejected probe: %+v", p)
	}
	// Through the backend, with unsaved settings and the stored secret.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if _, err := saveConfig(f.cfg(f.fp)); err != nil {
		t.Fatal(err)
	}
	b := &backend{}
	p, err := b.ProbeAPI(ctx, state.Settings{PVEHost: "pve-entry", APIURL: f.srv.URL, APITokenID: testTokenID, APIFingerprint: strings.ToLower(f.fp)})
	if err != nil || !p.TokenOK {
		t.Errorf("backend probe: %+v %v", p, err)
	}
	if strings.Contains(fmt.Sprintf("%#v", p), testSecret) {
		t.Error("the secret is in the probe")
	}
	if h := b.APITokenHelp(); !strings.Contains(h, "pveum role add NixlxcRead --privs \"VM.Audit\"") {
		t.Errorf("help: %s", h)
	}
}

func TestAPITokenHelp(t *testing.T) {
	h := apiTokenHelp()
	mustContain(t, h,
		"pveum role add NixlxcRead --privs \"VM.Audit\"",
		"pveum acl modify /vms --users nixlxc@pve --roles NixlxcRead",
		"pveum acl modify /vms --tokens 'nixlxc@pve!dashboard' --roles NixlxcRead",
		"--privsep 1 --expire",
		"both the user and the token",
		"only this once",
		"Datacenter, Permissions",
		"PVEAuditor",
		"openssl x509",
		"System, Certificates")
	for _, l := range strings.Split(h, "\n") {
		if len(l) > 100 && !strings.Contains(l, "openssl") && !strings.Contains(l, "pveum") {
			t.Errorf("long line: %q", l)
		}
	}
}

// setDelay changes the answer delay while handlers may be running.
func (f *fakePVE) setDelay(d time.Duration) {
	f.mu.Lock()
	f.delay = d
	f.mu.Unlock()
}
