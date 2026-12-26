package main

// The internal CA's settings (certs/settings.json) and its public
// certificates. modules/internal-tls.nix reads the same files.
//
//	certs/root.pem          the root certificate, which every device trusts
//	certs/root.cer          the same in binary, which phones and Windows open
//	certs/intermediate.pem  what the CA container signs with
//
// Until root.pem exists nothing uses the certificate network, on either side.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	caHost           = "ca"
	tlsDir           = "certs"
	tlsSettingsFile  = tlsDir + "/settings.json"
	rootPEMFile      = tlsDir + "/root.pem"
	rootDERFile      = tlsDir + "/root.cer"
	intermediateFile = tlsDir + "/intermediate.pem"
)

type tlsSettings struct {
	Domain       string            `json:"domain"`
	Bridge       string            `json:"bridge"` // the SDN vnet, a bridge on every node
	Zone         string            `json:"zone"`   // the SDN zone it is in
	Tag          int               `json:"tag"`
	MTU          int               `json:"mtu"`
	PrefixLength int               `json:"prefixLength"`
	Addresses    map[string]string `json:"addresses"` // host -> its address there
	// Clients: hosts that are there only to reach Gitea, without a certificate.
	Clients map[string]string `json:"clients,omitempty"`
}

var (
	reTLSDomain = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)
	// Proxmox: a letter first, eight characters at most.
	reSDNName = regexp.MustCompile(`^[a-z][a-z0-9]{0,7}$`)
)

func parseTLSSettings(data []byte) (*tlsSettings, error) {
	var s tlsSettings
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&s); err != nil {
		return nil, fmt.Errorf("%s: %w", tlsSettingsFile, err)
	}
	bad := func(f string, a ...any) (*tlsSettings, error) {
		return nil, fmt.Errorf("%s: %s", tlsSettingsFile, fmt.Sprintf(f, a...))
	}
	switch {
	case len(s.Domain) > 200 || !reTLSDomain.MatchString(s.Domain):
		return bad("domain %q is not a domain name in lower case", printable(s.Domain))
	case !reSDNName.MatchString(s.Bridge):
		return bad("bridge %q must be 1 to 8 lower-case letters and digits, a letter first", printable(s.Bridge))
	case !reSDNName.MatchString(s.Zone):
		return bad("zone %q must be 1 to 8 lower-case letters and digits, a letter first", printable(s.Zone))
	case s.Tag < 1 || s.Tag > 16777215:
		return bad("tag must be between 1 and 16777215")
	case s.MTU < 1280 || s.MTU > 9000:
		return bad("mtu must be between 1280 and 9000")
	case s.PrefixLength < 8 || s.PrefixLength > 30:
		return bad("prefixLength must be between 8 and 30")
	case s.Addresses[caHost] == "":
		return bad("addresses has none for %q", caHost)
	}
	for h := range s.Clients {
		if s.Addresses[h] != "" {
			return bad("%s is in both addresses and clients", printable(h))
		}
	}
	var network netip.Prefix
	seen := map[netip.Addr]string{}
	for _, h := range s.hosts() {
		a, err := netip.ParseAddr(s.address(h))
		if err != nil || !a.Is4() || !a.IsPrivate() {
			return bad("%s: %q is not a private IPv4 address", h, printable(s.address(h)))
		}
		if o := seen[a]; o != "" {
			return bad("%s and %s have the same address", o, h)
		}
		seen[a] = h
		p := netip.PrefixFrom(a, s.PrefixLength).Masked()
		if !network.IsValid() {
			network = p
		} else if p != network {
			return bad("%s is not in the same network as the others", h)
		}
	}
	return &s, nil
}

// address: the host's address on the certificate network, or "".
func (s *tlsSettings) address(host string) string {
	if a := s.Addresses[host]; a != "" {
		return a
	}
	return s.Clients[host]
}

// hosts: every host on the certificate network, sorted.
func (s *tlsSettings) hosts() []string {
	out := s.serviceHosts()
	for h := range s.Clients {
		out = append(out, h)
	}
	if s.Addresses[caHost] != "" {
		out = append(out, caHost)
	}
	sort.Strings(out)
	return out
}

// serviceHosts: the ones that get a certificate, sorted.
func (s *tlsSettings) serviceHosts() []string {
	var out []string
	for h := range s.Addresses {
		if h != caHost {
			out = append(out, h)
		}
	}
	sort.Strings(out)
	return out
}

func (r *Repo) tlsSettings() (*tlsSettings, error) {
	b, err := os.ReadFile(filepath.Join(r.Root, filepath.FromSlash(tlsSettingsFile)))
	if err != nil {
		return nil, err
	}
	return parseTLSSettings(b)
}

// tlsReady: the root certificate has been made.
func (r *Repo) tlsReady() bool {
	_, err := os.Stat(filepath.Join(r.Root, filepath.FromSlash(rootPEMFile)))
	return err == nil
}

// serviceName: the name a service host's certificate is for.
func (r *Repo) serviceName(s *tlsSettings, host string) (string, error) {
	c, err := r.LoadConf(host)
	if err != nil {
		return "", err
	}
	return tailnetName(host, c) + "." + s.Domain, nil
}

// certNIC: the second network card of the other hosts there, as pct wants it, or
// "" when the host has none (or not yet). The CA's only card is its first.
func (r *Repo) certNIC(host string) (string, error) {
	s, err := r.tlsSettings()
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if host == caHost || s.address(host) == "" || !r.tlsReady() {
		return "", nil
	}
	return fmt.Sprintf("name=eth1,bridge=%s,ip=manual,mtu=%d", s.Bridge, s.MTU), nil
}

// planNIC compares the second network card the repo wants for a running
// container with what it has. set: the pct arguments that add or correct it.
// Another card in that place is a blocker, never replaced.
func planNIC(want string, config []byte, vmid string) (set []string, blocker string, err error) {
	if want == "" {
		return nil, "", nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(config, &raw); err != nil {
		return nil, "", fmt.Errorf("unexpected container config from pvesh: %w", err)
	}
	have, wanted := nicOptions(jsonString(raw["net1"])), nicOptions(want)
	same := true
	for k, v := range wanted {
		// Proxmox may leave out ip=manual, which is its default.
		if have[k] != v && !(k == "ip" && have[k] == "") {
			same = false
		}
	}
	switch {
	case len(have) == 0:
		return []string{"--net1", want}, "", nil
	case same:
		return nil, "", nil
	case have["bridge"] != wanted["bridge"]:
		return nil, fmt.Sprintf("Container %s already has a second network card, on %s. nixlxc needs that place (net1) for the certificate network. Move or remove it in Proxmox first.", vmid, printable(have["bridge"])), nil
	}
	if mac := have["hwaddr"]; mac != "" {
		want += ",hwaddr=" + mac
	}
	return []string{"--net1", want}, "", nil
}

func nicOptions(s string) map[string]string {
	out := map[string]string{}
	for _, p := range strings.Split(s, ",") {
		if k, v, ok := strings.Cut(p, "="); ok {
			out[k] = v
		}
	}
	return out
}

// noCertNetwork: the blocker for a host whose node lacks the certificate
// network. The Certs tab makes that network; no setting leads to it.
func noCertNetwork(host, node, bridge string) string {
	return fmt.Sprintf("%s: %s doesn't have the certificate network (%s) yet. Create it on the Certs tab, step 1.", host, node, bridge)
}

// certPreflight: what a new container of the host needs from the Certs tab
// first. hasOwn: the node has the bridge in the host's container.conf. ours:
// that bridge is the certificate network, so its absence is covered here.
func (r *Repo) certPreflight(ctx context.Context, cl *Cluster, node, host string, c ContainerConf, hasOwn bool) (blockers []string, ours bool, err error) {
	s, err := r.tlsSettings()
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	nic, err := r.certNIC(host)
	if err != nil {
		return nil, false, err
	}
	ours = c["BRIDGE"] == s.Bridge
	found := true
	switch {
	case ours:
		found = hasOwn
	case nic != "":
		if found, err = hasBridge(ctx, cl, node, s.Bridge); err != nil {
			return nil, ours, err
		}
	}
	if !found {
		blockers = append(blockers, noCertNetwork(host, node, s.Bridge))
	}
	if host == caHost && !r.tlsReady() {
		blockers = append(blockers, host+": there is no root certificate yet. Make it on the Certs tab, step 2.")
	}
	return blockers, ours, nil
}

// hasBridge: whether the node has that bridge (an applied SDN network is one).
func hasBridge(ctx context.Context, cl *Cluster, node, bridge string) (bool, error) {
	out, err := cl.outputCtx(ctx, node, shjoin("bash", "-c", `[ ! -d "/sys/class/net/$1" ] || echo yes`, "nixlxc-bridge", bridge))
	return strings.TrimSpace(string(out)) == "yes", err
}
