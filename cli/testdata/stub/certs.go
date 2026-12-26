package main

// The internal CA's side of the stub: Proxmox's SDN, an offline host's system
// built here and copied in, step-ca in its container, and Caddy in the
// services' ones.
//
// A "system" is a store path whose name follows from the certificate it was
// built with; $STUB_DIR/systems/<name>.pem holds that certificate.

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// --- SDN: $STUB_DIR/sdn.json, and the bridge on each node once applied

type sdn struct {
	Zones   []map[string]any `json:"zones"`
	Vnets   []map[string]any `json:"vnets"`
	Applied bool             `json:"applied"`
}

func sdnFile() string { return filepath.Join(dir, "sdn.json") }

var reNodeZones = regexp.MustCompile(`^get /nodes/([a-z0-9-]+)/sdn/zones --output-format json$`)

// pveshSDN answers the calls the Certs tab makes. ok is false for any other.
func pveshSDN(args []string) (code int, ok bool) {
	var s sdn
	_ = readJSON(sdnFile(), &s)
	show := func(v any) (int, bool) {
		b, _ := json.Marshal(v)
		fmt.Println(string(b))
		return 0, true
	}
	opts := map[string]any{}
	for i := 2; i+1 < len(args); i += 2 {
		opts[strings.TrimPrefix(args[i], "--")] = args[i+1]
	}
	switch line := strings.Join(args, " "); {
	case line == "get /cluster/status --output-format json":
		return show([]map[string]any{{"type": "cluster", "name": "lab"},
			{"type": "node", "name": "pve1", "ip": "192.0.2.11", "online": 1},
			{"type": "node", "name": "pve2", "ip": "192.0.2.12", "online": 1},
			{"type": "node", "name": "pve3", "ip": "192.0.2.13", "online": 0}})
	case line == "get /cluster/sdn/zones --output-format json":
		return show(s.Zones)
	case line == "get /cluster/sdn/vnets --output-format json":
		return show(s.Vnets)
	case reNodeZones.MatchString(line):
		var up []map[string]any
		if s.Applied {
			for _, z := range s.Zones {
				up = append(up, map[string]any{"zone": z["zone"], "status": "available"})
			}
		}
		return show(up)
	case strings.HasPrefix(line, "create /cluster/sdn/zones "):
		s.Zones, s.Applied = append(s.Zones, opts), false
	case strings.HasPrefix(line, "create /cluster/sdn/vnets "):
		s.Vnets, s.Applied = append(s.Vnets, opts), false
	case line == "set /cluster/sdn":
		s.Applied = true
		for _, v := range s.Vnets {
			for _, n := range []string{"pve1", "pve2"} {
				os.MkdirAll(filepath.Join(dir, "nodes", n, "net", fmt.Sprint(v["vnet"])), 0o700)
			}
		}
	default:
		return 0, false
	}
	writeJSON(sdnFile(), s)
	return 0, true
}

// --- the offline build

var reBuild = regexp.MustCompile(`^(path:(/.+)|github:[A-Za-z0-9./-]+)#nixosConfigurations\.([a-z0-9-]+)\.config\.system\.build\.toplevel$`)

func systemFile(path string) string {
	return filepath.Join(dir, "systems", filepath.Base(path)+".pem")
}

func storePath(data []byte, name string) string {
	h := sha256.Sum256(append(data, name...))
	return "/nix/store/" + hex.EncodeToString(h[:16]) + "-" + name
}

// nixBuild: `nix build ...#nixosConfigurations.<host>...toplevel`, on this
// machine. STUB_BUILD_FAIL=1 makes it fail.
func nixBuild(args []string) int {
	m := reBuild.FindStringSubmatch(args[len(args)-1])
	line := strings.Join(args, " ")
	if m == nil || os.Getenv("STUB_NODE") != "" {
		return die("nix: unexpected %v", args)
	}
	if !strings.Contains(line, "--override-input nixpkgs github:NixOS/nixpkgs/") || !strings.Contains(line, "--no-write-lock-file") {
		return die("nix build of a host without the latest packages: %v", args)
	}
	appendLine("builds.log", args[len(args)-1])
	if os.Getenv("STUB_BUILD_FAIL") == "1" {
		return die("builder failed")
	}
	tree := m[2]
	if tree == "" {
		tree = os.Getenv("STUB_REPO")
	}
	pemData, err := os.ReadFile(filepath.Join(tree, "certs", "intermediate.pem"))
	if err != nil {
		return die("the built tree has no certificate: %v", err)
	}
	hosts := hostsFile(tree)
	p := storePath(append(append([]byte{}, pemData...), hosts...), "nixos-system-"+m[3])
	os.MkdirAll(filepath.Join(dir, "systems"), 0o700)
	os.WriteFile(systemFile(p), pemData, 0o600)
	os.WriteFile(systemFile(p)+".hosts", hosts, 0o600)
	fmt.Println(p)
	return 0
}

// hostsFile: the CA's /etc/hosts, as modules/internal-tls.nix makes it.
func hostsFile(tree string) []byte {
	var s struct {
		Domain    string            `json:"domain"`
		Addresses map[string]string `json:"addresses"`
	}
	if err := readJSON(filepath.Join(tree, "certs", "settings.json"), &s); err != nil {
		panic(err)
	}
	var l []string
	for h, a := range s.Addresses {
		name := h
		b, _ := os.ReadFile(filepath.Join(tree, "hosts", h, "container.conf"))
		if m := regexp.MustCompile(`(?m)^TAILNET_NAME=(.+)$`).FindSubmatch(b); m != nil {
			name = string(m[1])
		}
		if h != "ca" {
			l = append(l, a+" "+name+"."+s.Domain+"\n")
		}
	}
	sort.Strings(l)
	return []byte("127.0.0.1 localhost\n" + strings.Join(l, ""))
}

// closure: what a system consists of, references first.
func closure(system string) []string {
	return []string{storePath(nil, "glibc-2.40"), storePath(nil, "step-ca-0.30.2"), system}
}

// nixStore: nix-store on this machine.
func nixStore(args []string) int {
	switch {
	case len(args) == 3 && args[0] == "--query" && args[1] == "--requisites":
		fmt.Println(strings.Join(closure(args[2]), "\n"))
	case len(args) > 1 && args[0] == "--export":
		for _, p := range args[1:] {
			fmt.Println("NAR " + p)
		}
	default:
		return die("nix-store: unexpected %v", args)
	}
	return 0
}

// --- in a container

func lines(b []byte) []string { return strings.Fields(string(b)) }

func storeOf(id string) []string {
	b, _ := os.ReadFile(ctfs(id, "/nix/paths"))
	return lines(b)
}

func has(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// envValue: a variable in a secrets file of the container.
func envValue(id, file, name string) string {
	b, _ := os.ReadFile(ctfs(id, "/var/lib/secrets/"+file+".env"))
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, name+"="); ok {
			return v
		}
	}
	return ""
}

func parseCert(b []byte) *x509.Certificate {
	p, _ := pem.Decode(b)
	if p == nil {
		return nil
	}
	c, _ := x509.ParseCertificate(p.Bytes)
	return c
}

// caRuns: the CA in the container has a certificate and the key to it, which
// hosts/ca/default.nix checks before step-ca starts.
func caRuns(id string) (*x509.Certificate, *ecdsa.PrivateKey) {
	b, _ := os.ReadFile(ctfs(id, "/ca.pem"))
	cert := parseCert(b)
	raw, _ := base64.StdEncoding.DecodeString(envValue(id, "step-ca-keys", "INTERMEDIATE_KEY_B64"))
	p, _ := pem.Decode(raw)
	if cert == nil || p == nil {
		return nil, nil
	}
	k, _ := x509.ParsePKCS8PrivateKey(p.Bytes)
	ek, ok := k.(*ecdsa.PrivateKey)
	if !ok || !ek.PublicKey.Equal(cert.PublicKey) {
		return nil, nil
	}
	return cert, ek
}

var (
	reSwitch  = regexp.MustCompile(`^nix-env -p /nix/var/nix/profiles/system --set (\S+) && (\S+)/bin/switch-to-configuration switch 2>&1$`)
	reCaddy   = regexp.MustCompile(`^systemctl is-active --quiet caddy \|\| exit 3; cat /var/lib/caddy/.*/([a-z0-9.-]+)\.crt$`)
	printCert = `cat "$(sed -n 's/^ *"crt": "\(.*\)",$/\1/p' /etc/smallstep/ca.json)"`
)

// inContainerCerts: the commands of offline hosts and of the certificates. ok
// is false for any other.
func inContainerCerts(c ct, id, inner string) (code int, ok bool) {
	switch {
	case inner == "systemctl is-active --quiet basic.target && nix-store --version":
		fmt.Println("nix-store (Nix) 2.31.2")
	case inner == "xargs nix-store --check-validity --print-invalid":
		b, _ := io.ReadAll(os.Stdin)
		have := storeOf(id)
		for _, p := range lines(b) {
			if !has(have, p) {
				fmt.Println(p)
			}
		}
	case inner == "nix-store --import >/dev/null":
		b, _ := io.ReadAll(os.Stdin)
		have := storeOf(id)
		for _, p := range lines(b) {
			if p == "NAR" {
				continue
			}
			// Nix refuses a path whose references are not there yet.
			if strings.Contains(p, "-nixos-system-") {
				for _, need := range closure(p) {
					if need != p && !has(have, need) {
						return die("import of %s before %s", p, need), true
					}
				}
			}
			have = append(have, p)
		}
		os.MkdirAll(ctfs(id, "/nix"), 0o700)
		os.WriteFile(ctfs(id, "/nix/paths"), []byte(strings.Join(have, "\n")+"\n"), 0o600)
	case reSwitch.MatchString(inner):
		m := reSwitch.FindStringSubmatch(inner)
		if m[1] != m[2] || !has(storeOf(id), m[1]) {
			return die("switch to %s, which is not in the container", m[1]), true
		}
		b, err := os.ReadFile(systemFile(m[1]))
		if err != nil {
			return die("switch: %v", err), true
		}
		os.WriteFile(ctfs(id, "/ca.pem"), b, 0o600)
		hosts, _ := os.ReadFile(systemFile(m[1]) + ".hosts")
		os.WriteFile(ctfs(id, "/hosts"), hosts, 0o600)
		appendLine("switches.log", map[string]string{"vmid": id, "system": m[1]})
		if cert, _ := caRuns(id); cert == nil {
			fmt.Println("warning: the following units failed: step-ca-keys.service")
			return 4, true
		}
	case inner == "systemctl restart step-ca-keys.service":
		if cert, _ := caRuns(id); cert == nil {
			return 1, true
		}
	case inner == printCert, inner == "systemctl is-active --quiet step-ca && "+printCert+" && echo --hosts && cat /etc/hosts":
		if cert, _ := caRuns(id); cert == nil && inner != printCert {
			return 3, true
		}
		b, err := os.ReadFile(ctfs(id, "/ca.pem"))
		if err != nil {
			return 1, true
		}
		os.Stdout.Write(b)
		if inner != printCert {
			hosts, _ := os.ReadFile(ctfs(id, "/hosts"))
			fmt.Printf("--hosts\n%s", hosts)
		}
	case reCaddy.MatchString(inner):
		return caddy(c, id, reCaddy.FindStringSubmatch(inner)[1]), true
	default:
		return 0, false
	}
	return 0, true
}

// caddy: HTTPS is on once the host was rebuilt with the second network card,
// and it has a certificate if the CA runs.
func caddy(c ct, id, name string) int {
	var args []string
	readJSON(filepath.Join(dir, "created", id+".json"), &args)
	if _, err := os.Stat(ctfs(id, "/rebuilt-from")); err != nil || !has(args, "--net1") {
		return 3
	}
	for _, o := range loadCTs() {
		if o.Name != "ca" || o.Status != "running" {
			continue
		}
		cert, key := caRuns(fmt.Sprint(o.VMID))
		if cert == nil {
			break
		}
		leaf, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return die("%v", err)
		}
		der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(7), DNSNames: []string{name},
			NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().AddDate(0, 0, 90)}, cert, crypto.PublicKey(&leaf.PublicKey), key)
		if err != nil {
			return die("%v", err)
		}
		var b bytes.Buffer
		pem.Encode(&b, &pem.Block{Type: "CERTIFICATE", Bytes: der})
		os.Stdout.Write(b.Bytes())
		return 0
	}
	fmt.Fprintln(os.Stderr, "cat: no such file")
	return 1
}

// tailnetDomain: what the tailnet's names end in: Headscale's domain as it was
// at its last restart.
func tailnetDomain() string {
	if b, err := os.ReadFile(filepath.Join(dir, "tailnet-domain")); err == nil {
		return string(b)
	}
	return "tailnet.invalid"
}
