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
	"strings"
)

const defaultNFSOptions = "nfsvers=4,hard,noatime"

type Config struct {
	PVEHost       string // SSH target of the Proxmox entry node (root is implied)
	NASServer     string
	NASExportBase string
	NFSOptions    string
}

var configKeys = []string{"PVE_HOST", "NAS_SERVER", "NAS_EXPORT_BASE", "NFS_OPTIONS"}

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

var reConfigLine = regexp.MustCompile(`^([A-Z_]+)=(.*)$`)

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
		default:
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
	return nil
}

func (c *Config) hasNAS() bool { return c.NASServer != "" && c.NASExportBase != "" }

func (c *Config) render() []byte {
	var b strings.Builder
	b.WriteString("# nixlxc settings. Local to this machine, not part of the repo.\n")
	b.WriteString("# Edit with `nixlxc setup`. KEY=VALUE, parsed (never sourced).\n")
	fmt.Fprintf(&b, "PVE_HOST=%s\n", c.PVEHost)
	fmt.Fprintf(&b, "NAS_SERVER=%s\n", c.NASServer)
	fmt.Fprintf(&b, "NAS_EXPORT_BASE=%s\n", c.NASExportBase)
	fmt.Fprintf(&b, "NFS_OPTIONS=%s\n", c.NFSOptions)
	return []byte(b.String())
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
