package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KleinDev0/NixOS/cli/state"
)

func TestTLSSettings(t *testing.T) {
	r := &Repo{Root: ".."}
	s, err := r.tlsSettings()
	if err != nil {
		t.Fatal(err)
	}
	// Every host on the certificate network is a host of the repo.
	for _, h := range s.hosts() {
		if _, err := os.Stat(filepath.Join(r.Root, "hosts", h, "container.conf")); err != nil {
			t.Errorf("%s: %v", h, err)
		}
	}
	c, err := r.LoadConf(caHost)
	if err != nil {
		t.Fatal(err)
	}
	if c["BRIDGE"] != s.Bridge || c["OFFLINE"] != "yes" || c["TAILNET"] != "no" {
		t.Errorf("the ca container must be offline, off the tailnet and on %s: %v", s.Bridge, c)
	}
	ok := `{"domain":"c2","bridge":"certnet","zone":"certs","tag":50,"mtu":1450,"prefixLength":24,"addresses":{"ca":"10.50.0.2","music":"10.50.0.3"}}`
	if _, err := parseTLSSettings([]byte(ok)); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string][2]string{
		"domain":          {`"c2"`, `"C2/x"`},
		"long bridge":     {`"certnet"`, `"certificates"`},
		"no ca":           {`"ca":`, `"xx":`},
		"public address":  {`10.50.0.3`, `8.8.8.8`},
		"same address":    {`10.50.0.3`, `10.50.0.2`},
		"another network": {`10.50.0.3`, `10.51.0.3`},
		"unknown key":     {`"tag"`, `"tga"`},
	} {
		if _, err := parseTLSSettings([]byte(strings.Replace(ok, change[0], change[1], 1))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestCAKeys(t *testing.T) {
	now := time.Now()
	k, err := newCAKeys("c2", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkCA(k.rootCert, k.intCert, "c2", now); err != nil {
		t.Fatal(err)
	}
	if checkCA(k.rootCert, k.intCert, "example.com", now) == nil {
		t.Error("a root for another domain passed")
	}
	other, _ := newCAKeys("c2", now)
	if checkCA(k.rootCert, other.intCert, "c2", now) == nil {
		t.Error("an intermediate of another root passed")
	}
	if checkCA(k.rootCert, k.intCert, "c2", now.AddDate(intermediateYears, 0, 1)) == nil {
		t.Error("an expired intermediate passed")
	}

	// What a device decides about certificates the intermediate signs.
	roots, inters := x509.NewCertPool(), x509.NewCertPool()
	roots.AddCert(k.rootCert)
	inters.AddCert(k.intCert)
	sign := func(names []string, ips []net.IP) *x509.Certificate {
		t.Helper()
		lk, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		n, _ := newSerial()
		der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: n, DNSNames: names, IPAddresses: ips,
			NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}},
			k.intCert, &lk.PublicKey, k.intKey)
		if err != nil {
			t.Fatal(err)
		}
		c, _ := x509.ParseCertificate(der)
		return c
	}
	trusts := func(c *x509.Certificate, name string) bool {
		_, err := c.Verify(x509.VerifyOptions{Roots: roots, Intermediates: inters, DNSName: name})
		return err == nil
	}
	if !trusts(sign([]string{"music-01.c2"}, nil), "music-01.c2") {
		t.Error("our own service is refused")
	}
	if trusts(sign([]string{"bank.example.com"}, nil), "bank.example.com") {
		t.Error("the name constraint doesn't hold")
	}
	if trusts(sign(nil, []net.IP{net.IPv4(192, 0, 2, 1)}), "192.0.2.1") {
		t.Error("an address gets past the name constraint")
	}
}

func TestKeyEncoding(t *testing.T) {
	k, err := newCAKeys("c2", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	s, err := encodeKey(k.intKey)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(s, "\r\n ") {
		t.Error("the encoded key is not on one line")
	}
	got, err := decodeKey(s)
	if err != nil || !got.Equal(k.intKey) {
		t.Errorf("the key does not survive: %v", err)
	}
	for _, bad := range []string{"", "not base64!", "bm90IGEga2V5"} {
		if _, err := decodeKey(bad); err == nil || bad != "" && strings.Contains(err.Error(), bad) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	c, err := parseCertPEM(certPEM(k.rootCert))
	if err != nil || !c.Equal(k.rootCert) {
		t.Errorf("the certificate does not survive: %v", err)
	}
}

func TestCertNIC(t *testing.T) {
	want := "name=eth1,bridge=certnet,ip=manual,mtu=1450"
	for _, c := range []struct {
		name, config, set string
		blocked           bool
	}{
		{"none yet", `{"net0":"name=eth0,bridge=vmbr0,ip=dhcp"}`, want, false},
		{"as wanted", `{"net1":"name=eth1,bridge=certnet,hwaddr=BC:24:11:00:00:01,ip=manual,mtu=1450,type=veth"}`, "", false},
		{"ip left out", `{"net1":"name=eth1,bridge=certnet,hwaddr=BC:24:11:00:00:01,mtu=1450,type=veth"}`, "", false},
		{"other mtu keeps the address", `{"net1":"name=eth1,bridge=certnet,hwaddr=BC:24:11:00:00:01,mtu=1500"}`, want + ",hwaddr=BC:24:11:00:00:01", false},
		{"someone else's card", `{"net1":"name=eth1,bridge=vmbr1,ip=dhcp"}`, "", true},
	} {
		set, blocker, err := planNIC(want, []byte(c.config), "101")
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		if len(set) == 2 {
			got = set[1]
		}
		if got != c.set || (blocker != "") != c.blocked {
			t.Errorf("%s: set %q, blocker %q", c.name, got, blocker)
		}
	}
	if set, _, _ := planNIC("", []byte(`{}`), "101"); set != nil {
		t.Error("a host off the certificate network got a card")
	}
}

func TestOfflineHost(t *testing.T) {
	r := &Repo{Root: ".."}
	c, err := r.LoadConf(caHost)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(pctCreateArgs("120", caHost, c), " ")
	if !strings.Contains(args, "--net0 name=eth0,bridge=certnet,ip=manual") {
		t.Errorf("the CA's network card: %s", args)
	}
	good := "/nix/store/01vvddhhvsn5mql24dxq5799gwlzb7yz-step-ca-0.30.2\n"
	if p, err := parseStorePaths([]byte(good + good)); err != nil || len(p) != 2 {
		t.Errorf("%v %v", p, err)
	}
	for _, bad := range []string{"/etc/passwd", "/nix/store/x; rm -rf /", "/nix/store/01vvddhhvsn5mql24dxq5799gwlzb7yz-a/../../b"} {
		if _, err := parseStorePaths([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

// The CA can't be put on the tailnet by a key press on the Hosts tab.
func TestOfflineHostSettings(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "hosts", "ca")
	os.MkdirAll(p, 0o755)
	const conf = "OFFLINE=yes\nTAILNET=no\n"
	os.WriteFile(filepath.Join(p, "default.nix"), nil, 0o644)
	os.WriteFile(filepath.Join(p, "container.conf"), []byte(conf), 0o644)
	b := &backend{repo: &Repo{Root: root}}
	if _, _, err := b.SaveHost(context.Background(), caHost, state.HostSettings{Tailnet: true}, false); err == nil || !strings.Contains(err.Error(), "can't be on the tailnet") {
		t.Errorf("%v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(p, "container.conf")); string(got) != conf {
		t.Errorf("changed: %s", got)
	}
	if spec, err := b.hostSpec(caHost); err != nil || !spec.Offline {
		t.Errorf("%+v %v", spec, err)
	}
}

func TestCertNetworkClients(t *testing.T) {
	const f = `{"domain":"c2","bridge":"certnet","zone":"certs","tag":50,"mtu":1450,"prefixLength":24,"addresses":{"ca":"10.50.0.2","music":"10.50.0.3"},"clients":{%s}}`
	s, err := parseTLSSettings([]byte(fmt.Sprintf(f, `"headscale":"10.50.0.6"`)))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(s.hosts(), " "); got != "ca headscale music" {
		t.Errorf("hosts: %s", got)
	}
	if got := strings.Join(s.serviceHosts(), " "); got != "music" {
		t.Errorf("a client got a certificate: %s", got)
	}
	for _, c := range []string{`"headscale":"10.50.0.3"`, `"music":"10.50.0.6"`, `"headscale":"10.51.0.6"`, `"headscale":"8.8.8.8"`} {
		if _, err := parseTLSSettings([]byte(fmt.Sprintf(f, c))); err == nil {
			t.Errorf("accepted clients %s", c)
		}
	}
}

func TestRepoSource(t *testing.T) {
	// The real one, which Nix reads too.
	s, err := (&Repo{Root: ".."}).source()
	if err != nil || s.place() == "" {
		t.Fatal(s, err)
	}
	for _, c := range []string{`{}`, `{"source":"gitlab","github":"a/b","gitea":"a/b"}`, `{"source":"gitea","github":"a/b","gitea":"a/../b"}`,
		`{"source":"gitea","github":"a/b","gitea":"b"}`, `{"source":"gitea","github":"a/b","gitea":"a/b","x":1}`} {
		if _, err := parseRepoSource([]byte(c)); err == nil {
			t.Errorf("accepted %s", c)
		}
	}
}
