package main

// The optional Proxmox API transport for cluster reads. With a read-only API
// token in the settings, Backend.Cluster reads /cluster/resources, /nodes
// and each container's config over HTTPS instead of running pvesh over root
// SSH, so the cluster view loads without a root login. Everything that
// changes a node or enters a container still goes over SSH.
//
// TLS: with no fingerprint pinned, the server certificate must be signed by
// a CA this machine trusts, for the host name in the address (Go's standard
// verification). With a fingerprint pinned, the SHA-256 of the server's
// leaf certificate must equal it, checked in VerifyConnection, which runs on
// every connection, resumed ones included. There is no third mode: nothing
// is ever accepted unverified, and a failed API read does not fall back to
// SSH (see backend.Cluster). The token is a header on an HTTP request, and
// Go writes a request only after the TLS handshake (verification included)
// has succeeded, so a server that fails verification never sees it.
//
// The token secret lives in memory and in the 0600 settings file only. It
// is never put in an argv, the environment, a log line, an error, a plan or
// a snapshot: errors are built from fixed sentences, the token ID, the
// address and the server's status line, and every error text is scrubbed
// of the secret once more before it leaves this file.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KleinDev0/NixOS/cli/state"
)

const defaultAPIPort = "8006"

var (
	// user@realm!tokenid. Proxmox allows more in a user name; this is the
	// safe subset (nothing that could break the Authorization header).
	reAPITokenID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}@[A-Za-z][A-Za-z0-9._-]{1,63}![A-Za-z][A-Za-z0-9._-]{1,63}$`)
	// The secret Proxmox shows when the token is created is a UUID.
	reAPISecret = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)
	reHexFP     = regexp.MustCompile(`^[0-9A-Fa-f]{64}$`)
	reAPIHost   = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)
)

// --- settings ---------------------------------------------------------------

// normalizeAPIURL: https://host:port from what the user typed or pasted
// (a web UI address with its #v1:... fragment works). Only https, no user,
// no path, no query.
func normalizeAPIURL(v string) (string, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", false
	}
	u, err := url.Parse(v)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Opaque != "" ||
		(u.Path != "" && u.Path != "/") {
		return "", false
	}
	host, port := u.Hostname(), u.Port()
	if ip := net.ParseIP(host); ip == nil && !reAPIHost.MatchString(host) {
		return "", false
	}
	if port == "" {
		port = defaultAPIPort
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
		return "", false
	}
	return "https://" + net.JoinHostPort(host, port), true
}

// normalizeFingerprint: AA:BB:... (uppercase) from 64 hex digits, with or
// without colons, spaces, or openssl's "sha256 Fingerprint=" in front.
func normalizeFingerprint(v string) (string, bool) {
	v = strings.TrimSpace(v)
	if i := strings.Index(v, "="); i >= 0 && strings.EqualFold(strings.TrimSpace(v[:i]), "sha256 fingerprint") {
		v = v[i+1:]
	}
	v = strings.NewReplacer(":", "", " ", "").Replace(v)
	if !reHexFP.MatchString(v) {
		return "", false
	}
	return fpString(mustHex(v)), true
}

func mustHex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

// fpString: AA:BB:... for a raw digest.
func fpString(sum []byte) string {
	parts := make([]string, len(sum))
	for i, b := range sum {
		parts[i] = fmt.Sprintf("%02X", b)
	}
	return strings.Join(parts, ":")
}

func certFingerprint(raw []byte) string {
	s := sha256.Sum256(raw)
	return fpString(s[:])
}

func (c *Config) validateAPI() error {
	if c.APIURL != "" {
		if n, ok := normalizeAPIURL(c.APIURL); !ok || n != c.APIURL {
			return errors.New("PVE_API_URL must be https://<host>:<port>, for example https://192.0.2.10:8006")
		}
	}
	if c.APITokenID != "" && !reAPITokenID.MatchString(c.APITokenID) {
		return errors.New("PVE_API_TOKEN_ID must be the full token ID, user@realm!name, for example nixlxc@pve!dashboard")
	}
	if c.APITokenSecret != "" && !reAPISecret.MatchString(string(c.APITokenSecret)) {
		return errors.New("PVE_API_TOKEN_SECRET must be the token's secret as Proxmox showed it (a UUID, xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx)")
	}
	if (c.APITokenID == "") != (c.APITokenSecret == "") {
		return errors.New("PVE_API_TOKEN_ID and PVE_API_TOKEN_SECRET go together: set both, or neither")
	}
	if c.APIFingerprint != "" {
		if n, ok := normalizeFingerprint(c.APIFingerprint); !ok || n != c.APIFingerprint {
			return errors.New("PVE_API_FINGERPRINT must be a SHA-256 fingerprint, 32 two-digit hex numbers separated by colons (AA:BB:...)")
		}
	}
	return nil
}

// apiConfigured: cluster reads go through the API.
func (c *Config) apiConfigured() bool { return c.APITokenID != "" && c.APITokenSecret != "" }

// apiURL: the API address in use ("" when there is neither an address nor
// an entry node to derive it from).
func (c *Config) apiURL() string {
	if c.APIURL != "" {
		return c.APIURL
	}
	return defaultAPIURL(c.PVEHost)
}

func defaultAPIURL(pveHost string) string {
	if pveHost == "" {
		return ""
	}
	return "https://" + net.JoinHostPort(pveHost, defaultAPIPort)
}

// apiSettingsInto validates the API part of s into c. old supplies the
// stored secret, which an empty s.APITokenSecret keeps.
func apiSettingsInto(c *Config, s state.Settings, old *Config) []state.FieldError {
	var errs []state.FieldError
	bad := func(f, m string) { errs = append(errs, state.FieldError{Field: f, Message: m}) }
	if s.APITokenClear {
		c.APITokenID, c.APITokenSecret = "", ""
	} else {
		c.APITokenID = strings.TrimSpace(s.APITokenID)
		if sec := strings.TrimSpace(s.APITokenSecret); sec != "" {
			c.APITokenSecret = secret(sec)
		} else if old != nil && old.APITokenID != "" && old.APITokenID == c.APITokenID {
			// The stored secret belongs to the stored token ID only.
			c.APITokenSecret = old.APITokenSecret
		}
		switch {
		case c.APITokenID != "" && !reAPITokenID.MatchString(c.APITokenID):
			bad(state.FieldAPITokenID, "Give the full token ID as Proxmox shows it, user@realm!name, for example nixlxc@pve!dashboard.")
		case c.APITokenID == "" && c.APITokenSecret != "":
			bad(state.FieldAPITokenID, "Give the token ID that goes with the secret, for example nixlxc@pve!dashboard, or clear the token.")
		}
		switch {
		case c.APITokenSecret != "" && !reAPISecret.MatchString(string(c.APITokenSecret)):
			// Never echo what was typed: it may be a real secret with a typo.
			c.APITokenSecret = ""
			bad(state.FieldAPITokenSecret, "Paste the secret exactly as Proxmox showed it when the token was created: a UUID like xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx.")
		case c.APITokenID != "" && c.APITokenSecret == "":
			bad(state.FieldAPITokenSecret, "Paste the token's secret. Proxmox shows it only once, when the token is created; if it is lost, create a new token.")
		}
	}
	if v := strings.TrimSpace(s.APIURL); v != "" && v != s.APIURLDefault {
		n, ok := normalizeAPIURL(v)
		if !ok {
			bad(state.FieldAPIURL, "Use https:// with the node's host name or address and, if it isn't 8006, the port, for example https://192.0.2.10:8006.")
		} else if n != defaultAPIURL(c.PVEHost) {
			c.APIURL = n
		}
	}
	if v := strings.TrimSpace(s.APIFingerprint); v != "" {
		n, ok := normalizeFingerprint(v)
		if !ok {
			bad(state.FieldAPIFingerprint, "Use the certificate's SHA-256 fingerprint: 32 two-digit hex numbers separated by colons, as the node's Certificates panel or openssl shows it.")
		} else {
			c.APIFingerprint = n
		}
	}
	if c.apiConfigured() && c.apiURL() == "" {
		bad(state.FieldAPIURL, "Give the API address, or the Proxmox entry node it can be derived from.")
	}
	return errs
}

// --- client -----------------------------------------------------------------

// apiTestRoots replaces the system CA pool in tests. nil: the system pool.
var apiTestRoots *x509.CertPool

// errPinMismatch: the server's certificate isn't the pinned one.
type errPinMismatch struct{ got string }

func (e *errPinMismatch) Error() string { return "certificate fingerprint mismatch: " + e.got }

type pveAPI struct {
	base    string // https://host:port
	tokenID string
	secret  secret
	pin     string // AA:BB:..., or "" for system CAs
	client  *http.Client

	mu     sync.Mutex
	seenFP string // fingerprint of the certificate on the last verified connection
}

// apiTimeout bounds one request, connection included.
var apiTimeout = 20 * time.Second

func newPVEAPI(cfg *Config) (*pveAPI, error) {
	base := cfg.apiURL()
	if base == "" {
		return nil, errors.New("there is no Proxmox API address in the settings, and no entry node to derive it from")
	}
	if !cfg.apiConfigured() {
		return nil, errors.New("no Proxmox API token is set in the settings")
	}
	a := &pveAPI{base: base, tokenID: cfg.APITokenID, secret: cfg.APITokenSecret, pin: cfg.APIFingerprint}
	a.client = &http.Client{
		Transport: newAPITransport(a.pin, nil),
		Timeout:   apiTimeout,
		// A redirect would send the request (and the token) somewhere
		// else. The Proxmox API doesn't redirect, so none is followed.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return a, nil
}

// newAPITransport: a transport that verifies the server either against
// the pin or against the system CAs. record, if set, sees the leaf
// certificate of every connection that passed verification.
func newAPITransport(pin string, record func(*x509.Certificate)) *http.Transport {
	tc := &tls.Config{MinVersion: tls.VersionTLS12}
	if pin != "" {
		// Go's chain check is replaced, not dropped: VerifyConnection runs
		// on every handshake (resumed ones too) and fails it unless the
		// leaf certificate is exactly the pinned one.
		tc.InsecureSkipVerify = true
		tc.VerifyConnection = func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return &errPinMismatch{got: "(no certificate)"}
			}
			if got := certFingerprint(cs.PeerCertificates[0].Raw); got != pin {
				return &errPinMismatch{got: got}
			}
			if record != nil {
				record(cs.PeerCertificates[0])
			}
			return nil
		}
	} else {
		tc.RootCAs = apiTestRoots // nil: the system pool
		if record != nil {
			tc.VerifyConnection = func(cs tls.ConnectionState) error {
				// Runs after Go's own verification succeeded.
				if len(cs.PeerCertificates) > 0 {
					record(cs.PeerCertificates[0])
				}
				return nil
			}
		}
	}
	return &http.Transport{
		Proxy:                 nil, // straight to the node, never through a proxy
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		TLSClientConfig:       tc,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       60 * time.Second,
	}
}

func (a *pveAPI) close() {
	if t, ok := a.client.Transport.(*http.Transport); ok {
		t.CloseIdleConnections()
	}
}

// scrub: s with the secret removed, whatever put it there.
func (a *pveAPI) scrub(s string) string {
	if a.secret != "" {
		s = strings.ReplaceAll(s, string(a.secret), "(hidden)")
	}
	return s
}

func (a *pveAPI) fail(kind state.APIErrorKind, format string, args ...any) *state.APIError {
	return &state.APIError{Kind: kind, URL: a.base, Reason: a.scrub(fmt.Sprintf(format, args...))}
}

// get: GET /api2/json<path>, and the "data" member of the reply.
func (a *pveAPI) get(ctx context.Context, path string, q url.Values) (json.RawMessage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	u := a.base + "/api2/json" + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, a.fail(state.APIFailed, "The Proxmox API address %s can't be used: %s.", a.base, printable(err.Error()))
	}
	req.Header.Set("Authorization", "PVEAPIToken="+a.tokenID+"="+string(a.secret))
	req.Header.Set("Accept", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, state.ErrCancelled
		}
		return nil, a.transportError(err)
	}
	defer resp.Body.Close()
	if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		a.mu.Lock()
		a.seenFP = certFingerprint(resp.TLS.PeerCertificates[0].Raw)
		a.mu.Unlock()
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		if ctx.Err() != nil {
			return nil, state.ErrCancelled
		}
		return nil, a.fail(state.APIUnreachable, "The Proxmox API at %s stopped answering in the middle of a reply. Try again; if it keeps happening, check the network to the node.", a.base)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, a.statusError(resp, path)
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil || len(env.Data) == 0 || bytes.Equal(env.Data, []byte("null")) {
		return nil, a.fail(state.APIFailed, "The Proxmox API at %s sent an unexpected reply to GET %s. Check that the address points at a Proxmox VE node's API (port 8006).", a.base, path)
	}
	return env.Data, nil
}

// statusLine: the server's reason text for an error status (Proxmox puts
// its message there), printable and short.
func statusLine(resp *http.Response) string {
	s := strings.TrimSpace(strings.TrimPrefix(resp.Status, strconv.Itoa(resp.StatusCode)))
	s = printable(s)
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

func (a *pveAPI) statusError(resp *http.Response, path string) error {
	said := ""
	if s := statusLine(resp); s != "" {
		said = " Proxmox said: " + s + "."
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return a.fail(state.APIUnauthorized, "The Proxmox API at %s rejected the token %s.%s It is wrong, deleted or expired, or its user is disabled. "+
			"Check it under Datacenter, Permissions, API Tokens; if it is gone or expired, create a new one (see the API token help) and save its secret in Settings.", a.base, a.tokenID, said)
	case http.StatusForbidden:
		return a.fail(state.APIForbidden, "The token %s is not allowed to read %s.%s "+
			"Grant the role from the API token help (VM.Audit on /vms) to both the user and the token.", a.tokenID, path, said)
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return a.fail(state.APIFailed, "The server at %s answered with a redirect, which nixlxc does not follow. Check that the address is the node's API itself (https://<node>:8006).", a.base)
	}
	return a.fail(state.APIFailed, "The Proxmox API at %s answered GET %s with %d.%s", a.base, path, resp.StatusCode, said)
}

// transportError: a request that got no HTTP answer.
func (a *pveAPI) transportError(err error) error {
	var pm *errPinMismatch
	if errors.As(err, &pm) {
		return a.fail(state.APIFingerprintMismatch, "WARNING: the TLS certificate of %s does NOT match the pinned fingerprint, so nixlxc sent nothing to it, not even the token. "+
			"Pinned: %s. Presented: %s. "+
			"Either the certificate was reissued, or something is intercepting the connection. "+
			"Check on the node itself before pinning anything new: Proxmox web UI, the node, System, Certificates, or the openssl command in the API token help. "+
			"Pin the new fingerprint only if it matches what the node shows.", a.base, a.pin, pm.got)
	}
	var hn x509.HostnameError
	var ua x509.UnknownAuthorityError
	var ci x509.CertificateInvalidError
	var cv *tls.CertificateVerificationError
	switch {
	case errors.As(err, &hn):
		return a.fail(state.APIUntrusted, "The TLS certificate of %s is not valid for that name, so nixlxc sent nothing to it, not even the token. "+
			"Use the name the certificate was issued for, or pin the certificate's fingerprint in Settings after comparing it with the node's own (see the API token help).", a.base)
	case errors.As(err, &ua), errors.As(err, &ci), errors.As(err, &cv):
		return a.fail(state.APIUntrusted, "The TLS certificate of %s is not signed by a certificate authority this machine trusts, so nixlxc sent nothing to it, not even the token. "+
			"Proxmox uses a self-signed certificate by default. Compare its fingerprint with the node's own (see the API token help) and pin it in Settings.", a.base)
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return a.fail(state.APIUnreachable, "The Proxmox API at %s did not answer in time. Check that the node is up and that the address and port (normally 8006) are right.", a.base)
	}
	var oe *net.OpError
	if errors.As(err, &oe) || errors.Is(err, io.EOF) {
		return a.fail(state.APIUnreachable, "Can't connect to the Proxmox API at %s (%s). Check that the node is up and that the address and port (normally 8006) are right.", a.base, printable(lastLine(oe2s(oe, err))))
	}
	return a.fail(state.APIUnreachable, "Can't connect to the Proxmox API at %s. Check that the node is up and that the address and port (normally 8006) are right.", a.base)
}

func oe2s(oe *net.OpError, err error) string {
	if oe != nil && oe.Err != nil {
		return oe.Err.Error()
	}
	return err.Error()
}

// The same three reads as over SSH (pvesh is a CLI over this API, so the
// "data" member is the JSON pvesh prints).

func (a *pveAPI) resourcesJSON(ctx context.Context) ([]byte, error) {
	return a.get(ctx, "/cluster/resources", url.Values{"type": {"vm"}})
}

func (a *pveAPI) nodesJSON(ctx context.Context) ([]byte, error) {
	return a.get(ctx, "/nodes", nil)
}

func (a *pveAPI) ctConfigJSON(ctx context.Context, node, vmid string) ([]byte, error) {
	if !validNode(node) || !validVMID(vmid) {
		return nil, fmt.Errorf("invalid node %q or container %q", printable(node), printable(vmid))
	}
	return a.get(ctx, "/nodes/"+node+"/lxc/"+vmid+"/config", nil)
}

// checkPrivileges: the token must have VM.Audit on /vms, or Proxmox just
// lists no containers and every host would look undeployed. A token with
// VM.Audit only on some containers works, with a note.
func (a *pveAPI) checkPrivileges(ctx context.Context) (note string, err error) {
	data, err := a.get(ctx, "/access/permissions", url.Values{"path": {"/vms"}})
	if err != nil {
		return "", err
	}
	if hasPriv(data, "/vms", "VM.Audit") {
		return "", nil
	}
	data, err = a.get(ctx, "/access/permissions", nil)
	if err != nil {
		return "", err
	}
	var perms map[string]map[string]json.RawMessage
	_ = json.Unmarshal(data, &perms)
	some := 0
	for p, privs := range perms {
		if _, ok := privs["VM.Audit"]; ok && strings.HasPrefix(p, "/vms/") {
			some++
		}
	}
	if some > 0 {
		return fmt.Sprintf("The token %s may only see %d single guests, not all of /vms, so a container it can't see shows as not deployed. Grant VM.Audit on /vms instead (see the API token help).", a.tokenID, some), nil
	}
	return "", a.fail(state.APIForbidden, "The token %s has no VM.Audit privilege on /vms, so every host would look undeployed. "+
		"Grant the role from the API token help (VM.Audit on /vms) to both the user and the token.", a.tokenID)
}

func hasPriv(data []byte, path, priv string) bool {
	var perms map[string]map[string]json.RawMessage
	if json.Unmarshal(data, &perms) != nil {
		return false
	}
	_, ok := perms[path][priv]
	return ok
}

// entryNode: which node answered. The API has no "hostname", so: the node
// whose certificate fingerprint (in /nodes, readable without privileges)
// is the one this connection was verified with; else the node /cluster/
// status marks local (needs Sys.Audit on /, which the minimal role
// doesn't have); else the entry node's SSH name if it is a node name.
func (a *pveAPI) entryNode(ctx context.Context, nodesData []byte, pveHost string, nodes []Node) (string, string) {
	a.mu.Lock()
	seen := a.seenFP
	a.mu.Unlock()
	if seen != "" {
		var raw []struct {
			Node string `json:"node"`
			FP   string `json:"ssl_fingerprint"`
		}
		if json.Unmarshal(nodesData, &raw) == nil {
			for _, r := range raw {
				if fp, ok := normalizeFingerprint(r.FP); ok && fp == seen && validNode(r.Node) {
					return r.Node, ""
				}
			}
		}
	}
	if data, err := a.get(ctx, "/cluster/status", nil); err == nil {
		var raw []struct {
			Type  string          `json:"type"`
			Name  string          `json:"name"`
			Local json.RawMessage `json:"local"`
		}
		if json.Unmarshal(data, &raw) == nil {
			for _, r := range raw {
				l := strings.TrimSpace(string(r.Local))
				if r.Type == "node" && (l == "1" || l == "true") && validNode(r.Name) {
					return r.Name, ""
				}
			}
		}
	}
	for _, n := range nodes {
		if n.Name == pveHost {
			return n.Name, ""
		}
	}
	return "", "The API doesn't say which node answered, so no node is marked as the entry node."
}

// --- probe --------------------------------------------------------------------

// errCaptureOnly ends the capture handshake on purpose.
var errCaptureOnly = errors.New("capture only")

// captureCert opens a TLS connection only to look at the certificate the
// server presents, and aborts the handshake right after: no request, no
// token, nothing but the TLS hello is ever sent on it.
func captureCert(ctx context.Context, base string) ([]*x509.Certificate, error) {
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	var got []*x509.Certificate
	d := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 10 * time.Second},
		Config: &tls.Config{
			MinVersion: tls.VersionTLS12,
			ServerName: u.Hostname(),
			// Only to read the certificate: VerifyConnection keeps it and
			// fails the handshake, so this connection never carries data.
			InsecureSkipVerify: true,
			VerifyConnection: func(cs tls.ConnectionState) error {
				got = cs.PeerCertificates
				return errCaptureOnly
			},
		},
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	conn, err := d.DialContext(cctx, "tcp", u.Host)
	if conn != nil {
		conn.Close()
	}
	if len(got) > 0 {
		return got, nil
	}
	if err == nil {
		err = errors.New("no certificate")
	}
	return nil, err
}

// systemTrusts: whether the system CAs (apiTestRoots in tests) vouch for
// the chain, for that host name.
func systemTrusts(chain []*x509.Certificate, host string) bool {
	if len(chain) == 0 {
		return false
	}
	inter := x509.NewCertPool()
	for _, c := range chain[1:] {
		inter.AddCert(c)
	}
	_, err := chain[0].Verify(x509.VerifyOptions{Roots: apiTestRoots, Intermediates: inter, DNSName: host})
	return err == nil
}

// probe: see state.APIBackend.ProbeAPI. cfg has been validated.
func probeAPI(ctx context.Context, cfg *Config) state.APIProbe {
	p := state.APIProbe{URL: cfg.apiURL()}
	if p.URL == "" {
		p.Problem = "There is no API address yet. Set the Proxmox entry node, or the API address."
		return p
	}
	u, _ := url.Parse(p.URL)
	chain, err := captureCert(ctx, p.URL)
	if err != nil {
		p.Problem = fmt.Sprintf("Can't open a TLS connection to %s. Check that the node is up and that the address and port (normally 8006) are right.", p.URL)
		return p
	}
	leaf := chain[0]
	p.Fingerprint = certFingerprint(leaf.Raw)
	p.Subject, p.Issuer, p.NotAfter = printable(leaf.Subject.String()), printable(leaf.Issuer.String()), leaf.NotAfter
	switch {
	case cfg.APIFingerprint != "" && p.Fingerprint == cfg.APIFingerprint:
		p.Pinned = true
	case cfg.APIFingerprint != "":
		p.Problem = fmt.Sprintf("WARNING: the certificate %s presents does NOT match the pinned fingerprint, so the token was not sent. "+
			"Either the certificate was reissued, or something is intercepting the connection. "+
			"Compare the fingerprint shown here with the one on the node itself before pinning it.", p.URL)
		return p
	case systemTrusts(chain, u.Hostname()):
		p.SystemTrusted = true
	default:
		p.Problem = "This certificate is not signed by a certificate authority this machine trusts (Proxmox uses a self-signed one by default), so the token was not sent. " +
			"Compare the fingerprint shown here with the one on the node itself (see the API token help); if they match, pin it."
		return p
	}
	if !cfg.apiConfigured() {
		p.Problem = "The certificate is trusted, but no token is set yet, so only the certificate was checked."
		return p
	}
	a, err := newPVEAPI(cfg)
	if err != nil {
		p.Problem = sentence(err.Error())
		return p
	}
	defer a.close()
	note, err := a.checkPrivileges(ctx)
	if err == nil {
		_, err = a.nodesJSON(ctx)
	}
	var ae *state.APIError
	switch {
	case err == nil:
		p.TokenChecked, p.TokenOK, p.Problem = true, true, note
	case errors.As(err, &ae):
		p.TokenChecked = ae.Kind == state.APIUnauthorized || ae.Kind == state.APIForbidden || ae.Kind == state.APIFailed
		p.Problem = ae.Reason
	default:
		p.Problem = a.scrub(sentence(err.Error()))
	}
	return p
}

// --- help ---------------------------------------------------------------------

// apiTokenHelp: how to create the token, with the least it needs.
func apiTokenHelp() string {
	return `How to create a read-only Proxmox API token for nixlxc

With an API token, nixlxc reads the cluster view (nodes, containers, their
mount points) over the Proxmox HTTPS API, without a root SSH login. Deploying,
the NAS checks and anything inside a container still use SSH.

What the token needs, and nothing more:
  nixlxc reads GET /cluster/resources, GET /nodes, GET /nodes/<node>/lxc/<id>/config
  and GET /access/permissions. Of these, only the container list and configs need
  a privilege: VM.Audit on /vms (it lets the token see every guest's configuration,
  and change nothing). The node list and the token's own permissions need no
  privilege. So the least it needs is a custom role with the single privilege
  VM.Audit, granted on /vms.
  The built-in PVEAuditor role also works, but grants more: VM.GuestAgent.Audit,
  Sys.Audit, Datastore.Audit, SDN.Audit, Pool.Audit and Mapping.Audit. Granted on
  / it lets the token read node status and configuration, the cluster and HA
  configuration, storage, SDN, pools and mappings. nixlxc needs none of that.

With privilege separation (the default for new tokens, and what you want), the
token's permissions are the intersection of its user's and its own. So the role
must be granted to both the user and the token.

On any node, as root (Proxmox web UI, the node, Shell, or SSH):

  pveum role add NixlxcRead --privs "VM.Audit"
  pveum user add nixlxc@pve --comment "nixlxc read-only cluster view"
  pveum acl modify /vms --users nixlxc@pve --roles NixlxcRead
  pveum user token add nixlxc@pve dashboard --privsep 1 --expire $(date -d '+1 year' +%s) --comment "nixlxc"
  pveum acl modify /vms --tokens 'nixlxc@pve!dashboard' --roles NixlxcRead
  pveum user token permissions nixlxc@pve dashboard

  The user gets no password: it is only used through its token. The token add
  command prints the full token ID (nixlxc@pve!dashboard) and its secret, the
  "value". Proxmox shows the secret only this once and can't show it again:
  paste it into nixlxc's Settings right away. If it is lost, delete the token
  and create a new one. The last command shows what the token can do: VM.Audit
  on /vms, and nothing else.

The same in the web UI, under Datacenter, Permissions:
  1. Roles, Create: name NixlxcRead, privilege VM.Audit.
  2. Users, Add: user name nixlxc, realm pve (Proxmox VE authentication server).
  3. API Tokens, Add: user nixlxc@pve, token ID dashboard, keep Privilege
     Separation ticked, set an expiry date. Copy the secret from the dialog that
     follows; it is shown only once.
  4. Permissions, Add, User Permission: path /vms, user nixlxc@pve, role
     NixlxcRead, Propagate ticked.
  5. Permissions, Add, API Token Permission: path /vms, token
     nixlxc@pve!dashboard, role NixlxcRead, Propagate ticked.

Optional: letting the token make the certificate network (the Certs tab)
  Without this nixlxc does that one step over root SSH, which works just as well.
  With it, the token can change every SDN network of the cluster, so it is no
  longer read-only. It needs SDN.Allocate and SDN.Audit on /sdn, and Sys.Audit on
  / for the nodes' addresses:

  pveum role add NixlxcNetwork --privs "SDN.Allocate SDN.Audit"
  pveum role add NixlxcNodes --privs "Sys.Audit"
  pveum acl modify /sdn --users nixlxc@pve --roles NixlxcNetwork
  pveum acl modify /sdn --tokens 'nixlxc@pve!dashboard' --roles NixlxcNetwork
  pveum acl modify / --users nixlxc@pve --roles NixlxcNodes --propagate 0
  pveum acl modify / --tokens 'nixlxc@pve!dashboard' --roles NixlxcNodes --propagate 0

  It is only needed once. To take it back afterwards:
  pveum acl delete /sdn --users nixlxc@pve --roles NixlxcNetwork
  pveum acl delete /sdn --tokens 'nixlxc@pve!dashboard' --roles NixlxcNetwork

Expiry: give the token an expiry date, a year or less. Once it has passed, the
API rejects the token and nixlxc says so. To renew it, run
  pveum user token modify nixlxc@pve dashboard --expire $(date -d '+1 year' +%s) --regenerate 1
which prints a new secret, again only once, and save that in Settings.

The certificate: Proxmox nodes use a self-signed certificate by default, which
this machine can't verify on its own. nixlxc shows the SHA-256 fingerprint the
server presents; compare it with the node's own and, if they match, pin it in
Settings. nixlxc then accepts exactly that certificate and nothing else, and
never sends the token to a server that fails the check. To read the fingerprint
on the node the API address points at (each node has its own certificate):
  web UI: the node, System, Certificates, the Fingerprint column of the
  certificate used for the API (pveproxy-ssl.pem if there is one, otherwise
  pve-ssl.pem); or in the node's Shell:
  f=/etc/pve/local/pveproxy-ssl.pem; [ -e "$f" ] || f=/etc/pve/local/pve-ssl.pem; openssl x509 -in "$f" -noout -fingerprint -sha256
When the certificate is renewed, the pin stops matching and nixlxc says so:
check the new fingerprint the same way before pinning it. If the node has a
certificate from a public CA for its DNS name, leave the fingerprint empty and
use that name in the API address instead.

The API address defaults to https://<Proxmox entry node>:8006. If the entry
node in the settings is an alias from ~/.ssh/config, set the API address to the
node's real name or address.
`
}

// --- the cluster view over the API ----------------------------------------------

// clusterSource: where the three raw cluster reads come from.
type clusterSource interface {
	resourcesJSON(ctx context.Context) ([]byte, error)
	nodesJSON(ctx context.Context) ([]byte, error)
	ctConfigJSON(ctx context.Context, node, vmid string) ([]byte, error)
}

var (
	_ clusterSource = (*Cluster)(nil)
	_ clusterSource = (*pveAPI)(nil)
)
