package main

// The repo is the source of truth: hosts come from hosts/*/default.nix,
// container settings from hosts/<host>/container.conf.

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	githubRepo     = "KleinDev0/NixOS" // where public-repo containers build from
	templateHost   = "lxc-template"    // base image, never deployed
	headscaleHost  = "headscale"       // deployed first; mints tailnet keys
	commonTarget   = "common"          // secrets/common: rendered for every host
	nasRoot        = "/mnt/nas"
	nasMarker      = ".nas"
	nixosBin       = "/run/current-system/sw/bin"
	secretsDirInCT = "/var/lib/secrets"
)

type Repo struct {
	Root string
}

func isRepoRoot(d string) bool {
	for _, p := range []string{"flake.nix", "hosts", "secrets"} {
		if _, err := os.Stat(filepath.Join(d, p)); err != nil {
			return false
		}
	}
	return true
}

// findRepo: $NIXLXC_REPO, else the nearest parent of the working directory
// that has flake.nix, hosts/ and secrets/.
func findRepo() (*Repo, error) {
	if d := os.Getenv("NIXLXC_REPO"); d != "" {
		abs, err := filepath.Abs(d)
		if err != nil || !isRepoRoot(abs) {
			return nil, fmt.Errorf("NIXLXC_REPO=%s is not a checkout of this repo", d)
		}
		return &Repo{Root: abs}, nil
	}
	d, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	for {
		if isRepoRoot(d) {
			return &Repo{Root: d}, nil
		}
		parent := filepath.Dir(d)
		if parent == d {
			return nil, errors.New("not inside a checkout of the NixOS configs repo (no flake.nix + hosts/ + secrets/ here or above). cd into your clone first")
		}
		d = parent
	}
}

func (r *Repo) rel(p string) string {
	if s, err := filepath.Rel(r.Root, p); err == nil {
		return s
	}
	return p
}

// Hosts: every deployable host, sorted.
func (r *Repo) Hosts() ([]string, error) {
	ents, err := os.ReadDir(filepath.Join(r.Root, "hosts"))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range ents {
		n := e.Name()
		if !e.IsDir() || n == templateHost || !validRepoHost(n) {
			continue
		}
		if _, err := os.Stat(filepath.Join(r.Root, "hosts", n, "default.nix")); err == nil {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
}

// ValidateHost: must be a deployable host defined in this repo.
func (r *Repo) ValidateHost(h string) error {
	if !validRepoHost(h) {
		return fmt.Errorf("invalid host name: '%s'", printable(h))
	}
	if h == templateHost {
		return errors.New("lxc-template is the base image, not a deployable host")
	}
	if _, err := os.Stat(filepath.Join(r.Root, "hosts", h, "default.nix")); err != nil {
		hs, _ := r.Hosts()
		return fmt.Errorf("no host '%s' in this repo (hosts: %s)", h, strings.Join(hs, ", "))
	}
	return nil
}

// --- container.conf ---------------------------------------------------------

// confDefaults lists every supported key with its default.
var confDefaults = map[string]string{
	"TEMPLATE":     "local:vztmpl/" + baseImageFile, // template volume; nixlxc uploads this one
	"STORAGE":      "local-lvm",                     // storage for the root disk
	"DISK":         "16",                            // GiB
	"CORES":        "2",
	"MEMORY":       "2048", // MiB
	"SWAP":         "512",  // MiB
	"BRIDGE":       "vmbr0",
	"VLAN":         "", // VLAN tag, empty for none
	"HWADDR":       "", // fixed MAC (for a DHCP reservation), empty for random
	"ONBOOT":       "1",
	"TAILNET":      "yes",                               // join the tailnet; only read by nixlxc
	"OFFLINE":      "no",                                // no internet: its system is built here and copied in (offline.go)
	"TAILNET_NAME": "",                                  // its name on the tailnet, empty for the host name (modules/host-conf.nix)
	"WEB_PORT":     "",                                  // where port 80 on the tailnet leads, empty for nowhere (modules/host-conf.nix)
	"MP0":          "", "MP1": "", "MP2": "", "MP3": "", // bind mounts, pct --mpN syntax
}

// confValid: what each value may look like. Values end up in a remote command
// line (quoted anyway), so anything unexpected is rejected early.
var confValid = map[string]*regexp.Regexp{
	"TEMPLATE":     regexp.MustCompile(`^[A-Za-z0-9._-]+:[A-Za-z0-9._/-]+$`),
	"STORAGE":      regexp.MustCompile(`^[A-Za-z0-9._-]+$`),
	"DISK":         regexp.MustCompile(`^[1-9][0-9]{0,5}$`),
	"CORES":        regexp.MustCompile(`^[1-9][0-9]{0,3}$`),
	"MEMORY":       regexp.MustCompile(`^[1-9][0-9]{0,7}$`),
	"SWAP":         regexp.MustCompile(`^[0-9]{1,8}$`),
	"BRIDGE":       regexp.MustCompile(`^[A-Za-z0-9._-]+$`),
	"VLAN":         regexp.MustCompile(`^([1-9][0-9]{0,3})?$`),
	"HWADDR":       regexp.MustCompile(`^(([0-9A-Fa-f]{2}:){5}[0-9A-Fa-f]{2})?$`),
	"ONBOOT":       regexp.MustCompile(`^[01]$`),
	"TAILNET":      regexp.MustCompile(`^(yes|no)$`),
	"OFFLINE":      regexp.MustCompile(`^(yes|no)$`),
	"TAILNET_NAME": regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)?$`),
	"WEB_PORT":     regexp.MustCompile(`^([1-9][0-9]{0,4})?$`),
	"MP0":          regexp.MustCompile(`^[A-Za-z0-9/_.,=:-]*$`),
	"MP1":          regexp.MustCompile(`^[A-Za-z0-9/_.,=:-]*$`),
	"MP2":          regexp.MustCompile(`^[A-Za-z0-9/_.,=:-]*$`),
	"MP3":          regexp.MustCompile(`^[A-Za-z0-9/_.,=:-]*$`),
}

type ContainerConf map[string]string

var reConfLine = regexp.MustCompile(`^([A-Z0-9_]+)=(.*)$`)
var reCommentOrBlank = regexp.MustCompile(`^[ \t]*(#|$)`)

// parseContainerConf: defaults, then KEY=VALUE lines. Parsed, never sourced.
// Unknown keys and malformed lines are errors.
func parseContainerConf(rd io.Reader, name string) (ContainerConf, error) {
	c := ContainerConf{}
	for k, v := range confDefaults {
		c[k] = v
	}
	sc := bufio.NewScanner(rd)
	n := 0
	for sc.Scan() {
		n++
		line := sc.Text()
		if reCommentOrBlank.MatchString(line) {
			continue
		}
		m := reConfLine.FindStringSubmatch(line)
		if m == nil {
			return nil, fmt.Errorf("%s:%d: bad line: %s", name, n, printable(line))
		}
		key, val := m[1], m[2]
		if _, ok := confDefaults[key]; !ok {
			return nil, fmt.Errorf("%s:%d: unknown key: %s", name, n, key)
		}
		if !confValid[key].MatchString(val) {
			return nil, fmt.Errorf("%s:%d: invalid value for %s: %s", name, n, key, printable(val))
		}
		c[key] = val
	}
	if p, _ := strconv.Atoi(c["WEB_PORT"]); p > 65535 {
		return nil, fmt.Errorf("%s: WEB_PORT is not a port: %d", name, p)
	}
	return c, sc.Err()
}

// LoadConf: the host's container.conf (defaults if the file is missing).
func (r *Repo) LoadConf(host string) (ContainerConf, error) {
	p := filepath.Join(r.Root, "hosts", host, "container.conf")
	f, err := os.Open(p)
	if errors.Is(err, os.ErrNotExist) {
		return parseContainerConf(strings.NewReader(""), r.rel(p))
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parseContainerConf(f, r.rel(p))
}

// NASSources: the /mnt/nas/<app> sources in the MPn entries.
func (c ContainerConf) NASSources() []string {
	var out []string
	for _, k := range []string{"MP0", "MP1", "MP2", "MP3"} {
		src, _, _ := strings.Cut(c[k], ",")
		if strings.HasPrefix(src, nasRoot+"/") {
			out = append(out, src)
		}
	}
	return out
}

// NASApps: unique app names (sorted) from every host's NAS mounts.
func (r *Repo) NASApps() ([]string, error) {
	hosts, err := r.Hosts()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for _, h := range hosts {
		c, err := r.LoadConf(h)
		if err != nil {
			return nil, err
		}
		for _, src := range c.NASSources() {
			app := filepath.Base(src)
			if !validApp(app) || filepath.Dir(src) != nasRoot {
				return nil, fmt.Errorf("hosts/%s/container.conf: NAS source %s must be %s/<app>", h, src, nasRoot)
			}
			if !seen[app] {
				seen[app] = true
				out = append(out, app)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// consoleMode: what Proxmox's Console button opens. "shell" is a root shell in
// the container (lxc-attach). "console" shows a blank screen, and "tty" asks
// for a login, which no user has a password for.
const consoleMode = "shell"

// needsConsoleMode: whether a container has another console mode, given its
// config from pvesh. One that names none has Proxmox's default, tty.
func needsConsoleMode(config []byte) (bool, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(config, &raw); err != nil {
		return false, fmt.Errorf("unexpected container config from pvesh: %w", err)
	}
	return jsonString(raw["cmode"]) != consoleMode, nil
}

// pctCreateArgs: the exact `pct create` arguments for a host, as the bash
// deploy script built them.
func pctCreateArgs(vmid, host string, c ContainerConf) []string {
	ip := "dhcp"
	if offline(c) {
		ip = "manual" // its address is in its NixOS configuration
	}
	net := "name=eth0,bridge=" + c["BRIDGE"] + ",ip=" + ip
	if c["VLAN"] != "" {
		net += ",tag=" + c["VLAN"]
	}
	if c["HWADDR"] != "" {
		net += ",hwaddr=" + c["HWADDR"]
	}
	args := []string{
		"create", vmid, c["TEMPLATE"],
		"--hostname", host,
		"--description", "NixOS: nixosConfigurations." + host + " (github.com/" + githubRepo + ")",
		"--ostype", "unmanaged",
		"--unprivileged", "1",
		"--features", "nesting=1",
		"--cores", c["CORES"],
		"--memory", c["MEMORY"],
		"--swap", c["SWAP"],
		"--rootfs", c["STORAGE"] + ":" + c["DISK"],
		"--net0", net,
		"--onboot", c["ONBOOT"],
		"--cmode", consoleMode,
		"--dev0", "/dev/net/tun", // Tailscale
	}
	for i, k := range []string{"MP0", "MP1", "MP2", "MP3"} {
		if c[k] != "" {
			args = append(args, fmt.Sprintf("--mp%d", i), c[k])
		}
	}
	return args
}

// setConf returns container.conf text with the key set. An existing line is
// changed in place; a new one goes to the end, under its comment.
func setConf(s, key, val, comment string) string {
	re := regexp.MustCompile(`(?m)^` + key + `=.*$`)
	if re.MatchString(s) {
		return re.ReplaceAllLiteralString(s, key+"="+val)
	}
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	return s + "# " + comment + "\n" + key + "=" + val + "\n"
}

// tailnetOnly: the host opens its service port on the tailnet interface.
func (r *Repo) tailnetOnly(host string) bool {
	b, _ := os.ReadFile(filepath.Join(r.Root, "hosts", host, "default.nix"))
	return strings.Contains(string(b), "interfaces.tailscale0")
}
