package main

// Local, per-user settings that identify the user's infrastructure. They
// live in ${XDG_CONFIG_HOME:-~/.config}/nixlxc/config (0600), never in the
// repo. KEY=VALUE lines, parsed, never sourced.

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const defaultNFSOptions = "nfsvers=4,hard,noatime"

type Config struct {
	PVEHost       string // SSH target of the Proxmox entry node (root is implied)
	NASServer     string
	NASExportBase string
	NFSOptions    string
	// NASPaths: per-app export path overrides, keyed by the part after
	// NAS_PATH_ (the app name uppercased, see nasPathKey).
	NASPaths map[string]string

	// The optional Proxmox API for cluster reads (see pveapi.go). The API is
	// used when both token parts are set.
	APIURL         string // https://host[:port]; "" means https://<PVEHost>:8006
	APITokenID     string // user@realm!name
	APITokenSecret secret // the token's secret (a UUID)
	APIFingerprint string // pinned SHA-256 of the server certificate, AA:BB:...
}

// secret holds a credential. It prints as a placeholder, so a Config can
// never leak it through fmt (%v, %+v, %#v, %s, %q).
type secret string

func (secret) String() string   { return "(hidden)" }
func (secret) GoString() string { return "(hidden)" }

var configKeys = []string{"PVE_HOST", "NAS_SERVER", "NAS_EXPORT_BASE", "NFS_OPTIONS", "NAS_PATH_<APP>",
	"PVE_API_URL", "PVE_API_TOKEN_ID", "PVE_API_TOKEN_SECRET", "PVE_API_FINGERPRINT"}

func configPath() (string, error) {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" || !filepath.IsAbs(base) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("can't find the config directory: %w", err)
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "nixlxc", "config"), nil
}

var reConfigLine = regexp.MustCompile(`^([A-Z0-9_]+)=(.*)$`)

// parseConfig reads KEY=VALUE lines. Blank lines and lines starting with #
// are ignored; unknown keys, duplicate keys and invalid values are errors.
func parseConfig(r io.Reader) (*Config, error) {
	c := &Config{NFSOptions: defaultNFSOptions}
	seen := map[string]bool{}
	sc := bufio.NewScanner(r)
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		m := reConfigLine.FindStringSubmatch(line)
		if m == nil {
			return nil, fmt.Errorf("line %d: expected KEY=VALUE", n)
		}
		key, val := m[1], strings.TrimSpace(m[2])
		if seen[key] {
			return nil, fmt.Errorf("line %d: %s is set twice", n, key)
		}
		seen[key] = true
		switch key {
		case "PVE_HOST":
			c.PVEHost = val
		case "NAS_SERVER":
			c.NASServer = val
		case "NAS_EXPORT_BASE":
			c.NASExportBase = val
		case "NFS_OPTIONS":
			if val == "" {
				val = defaultNFSOptions
			}
			c.NFSOptions = val
		case "PVE_API_URL":
			c.APIURL = val
		case "PVE_API_TOKEN_ID":
			c.APITokenID = val
		case "PVE_API_TOKEN_SECRET":
			c.APITokenSecret = secret(val)
		case "PVE_API_FINGERPRINT":
			c.APIFingerprint = val
		default:
			if suffix, ok := strings.CutPrefix(key, nasPathPrefix); ok && reNASPathSuffix.MatchString(suffix) {
				if c.NASPaths == nil {
					c.NASPaths = map[string]string{}
				}
				c.NASPaths[suffix] = val
				continue
			}
			return nil, fmt.Errorf("line %d: unknown key %s (known: %s)", n, key, strings.Join(configKeys, ", "))
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return c, c.validate()
}

func (c *Config) validate() error {
	if c.PVEHost != "" && !validSSHTarget(c.PVEHost) {
		return errors.New("PVE_HOST must be a host name, address or ~/.ssh/config alias (no user@, no port)")
	}
	if c.NASServer != "" && !validNASServer(c.NASServer) {
		return errors.New("NAS_SERVER must be a host name or address")
	}
	if c.NASExportBase != "" && !validNASExport(c.NASExportBase) {
		return errors.New("NAS_EXPORT_BASE must be an absolute path like /mnt/<pool>/data")
	}
	if !validNFSOptions(c.NFSOptions) {
		return errors.New("NFS_OPTIONS has unexpected characters")
	}
	for _, k := range c.nasPathKeys() {
		if !reNASPathSuffix.MatchString(k) {
			return fmt.Errorf("%s%s: not a valid app name", nasPathPrefix, k)
		}
		if !validNASExport(c.NASPaths[k]) {
			return fmt.Errorf("%s%s must be an absolute path like /mnt/<pool>/media/<app> (letters, digits, . _ - / only)", nasPathPrefix, k)
		}
	}
	return c.validateAPI()
}

func (c *Config) hasNAS() bool { return c.NASServer != "" && c.NASExportBase != "" }

func (c *Config) render() []byte { return []byte(c.renderAs(false)) }

// renderForDisplay: the file as render() writes it, with the token secret
// replaced by a placeholder, for showing what will be saved.
func (c *Config) renderForDisplay() string { return c.renderAs(true) }

func (c *Config) renderAs(redact bool) string {
	var b strings.Builder
	b.WriteString("# nixlxc settings. Local to this machine, not part of the repo.\n")
	b.WriteString("# Edit it with `nixlxc setup` (the dashboard's Settings tab). KEY=VALUE, never sourced.\n")
	fmt.Fprintf(&b, "PVE_HOST=%s\n", c.PVEHost)
	fmt.Fprintf(&b, "NAS_SERVER=%s\n", c.NASServer)
	fmt.Fprintf(&b, "NAS_EXPORT_BASE=%s\n", c.NASExportBase)
	fmt.Fprintf(&b, "NFS_OPTIONS=%s\n", c.NFSOptions)
	for _, k := range c.nasPathKeys() {
		fmt.Fprintf(&b, "%s%s=%s\n", nasPathPrefix, k, c.NASPaths[k])
	}
	if c.APIURL != "" {
		fmt.Fprintf(&b, "PVE_API_URL=%s\n", c.APIURL)
	}
	if c.APITokenID != "" {
		fmt.Fprintf(&b, "PVE_API_TOKEN_ID=%s\n", c.APITokenID)
	}
	if c.APITokenSecret != "" {
		v := string(c.APITokenSecret)
		if redact {
			v = "(hidden, stored)"
		}
		fmt.Fprintf(&b, "PVE_API_TOKEN_SECRET=%s\n", v)
	}
	if c.APIFingerprint != "" {
		fmt.Fprintf(&b, "PVE_API_FINGERPRINT=%s\n", c.APIFingerprint)
	}
	return b.String()
}

// loadConfig returns the config, or (nil, nil) if the file doesn't exist.
func loadConfig() (*Config, error) {
	p, err := configPath()
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Mode().Perm()&0o077 != 0 {
		warnf("%s is readable by others (mode %o). Fixing it to 0600", p, st.Mode().Perm())
		_ = os.Chmod(p, 0o600)
	}
	c, err := parseConfig(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	return c, nil
}

// saveConfig writes the file atomically, 0600 in a 0700 directory.
func saveConfig(c *Config) (string, error) {
	if err := c.validate(); err != nil {
		return "", err
	}
	p, err := configPath()
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	_ = os.Chmod(dir, 0o700)
	tmp, err := os.CreateTemp(dir, ".config.")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return "", err
	}
	if _, err := tmp.Write(c.render()); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	return p, os.Rename(tmp.Name(), p)
}

// --- per-app NAS export paths --------------------------------------------------
// By default an app's dataset is exported at NAS_EXPORT_BASE/<app>. An app
// whose data lives elsewhere on the NAS gets NAS_PATH_<APP>=<export path>.

const nasPathPrefix = "NAS_PATH_"

var reNASPathSuffix = regexp.MustCompile(`^[A-Z0-9][A-Z0-9_]*$`)

// nasPathKey: the config key suffix for an app ("navidrome" -> "NAVIDROME").
func nasPathKey(app string) string {
	return strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(app))
}

func (c *Config) nasPathKeys() []string {
	keys := make([]string, 0, len(c.NASPaths))
	for k := range c.NASPaths {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// NASExport: where the app's dataset is exported on the NAS, and whether
// that is a per-app override. Empty if neither an override nor the base is set.
func (c *Config) NASExport(app string) (path string, custom bool) {
	if p := c.NASPaths[nasPathKey(app)]; p != "" {
		return p, true
	}
	if c.NASExportBase == "" {
		return "", false
	}
	return c.NASExportBase + "/" + app, false
}

// setNASPath sets (path != "") or removes an app's override.
func (c *Config) setNASPath(app, path string) {
	k := nasPathKey(app)
	if path == "" {
		delete(c.NASPaths, k)
		return
	}
	if c.NASPaths == nil {
		c.NASPaths = map[string]string{}
	}
	c.NASPaths[k] = path
}

// unusedNASPaths: override keys (full NAS_PATH_<APP> names) for apps the repo
// doesn't use. Kept, but worth a warning.
func (c *Config) unusedNASPaths(apps []string) []string {
	used := map[string]bool{}
	for _, a := range apps {
		used[nasPathKey(a)] = true
	}
	var out []string
	for _, k := range c.nasPathKeys() {
		if !used[k] {
			out = append(out, nasPathPrefix+k)
		}
	}
	return out
}

// clone: a deep copy (the overrides map is not shared).
func (c *Config) clone() *Config {
	d := *c
	d.NASPaths = nil
	for k, v := range c.NASPaths {
		if d.NASPaths == nil {
			d.NASPaths = map[string]string{}
		}
		d.NASPaths[k] = v
	}
	return &d
}

// settingsPathForMsg: the settings file, for messages.
func settingsPathForMsg() string {
	p, err := configPath()
	if err != nil {
		return "the settings file"
	}
	return p
}
