package main

import (
	"os/exec"
	"strings"
	"testing"
)

func TestShqTable(t *testing.T) {
	cases := map[string]string{
		"":              "''",
		"abc":           "abc",
		"/var/lib/x":    "/var/lib/x",
		"a b":           "'a b'",
		"it's":          `'it'\''s'`,
		"$(id)":         "'$(id)'",
		"`id`":          "'`id`'",
		"a\nb":          "'a\nb'",
		"*":             "'*'",
		"~root":         "'~root'",
		"x;rm -rf /":    "'x;rm -rf /'",
		"--flag=v":      "--flag=v",
		"''":            `''\'''\'''`,
		"github:o/r#h":  "'github:o/r#h'",
		"a\\b":          `'a\b'`,
		"\"dq\"":        `'"dq"'`,
		"tab\there":     "'tab\there'",
		"name=eth0,x=1": "name=eth0,x=1",
	}
	for in, want := range cases {
		if got := shq(in); got != want {
			t.Errorf("shq(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestShqRoundTrip runs quoted words through a real POSIX shell and checks
// they come back byte for byte.
func TestShqRoundTrip(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	nasty := []string{
		"", " ", "'", "''", "'\"'", "$(touch /tmp/pwned)", "`touch /tmp/pwned`",
		"a\nb\n", "\n", "$HOME", "${IFS}", "!", "\\", "\\'", "a'b'c", "*?[]",
		"~", "-n", "--", "x;y&z|w", "<>", "#comment", "é ü 日本", "\t\r",
		strings.Repeat("'$(x)'", 20),
	}
	for _, s := range nasty {
		// printf %s\x00 so trailing newlines survive command substitution.
		cmd := "printf '%s' " + shjoin(s)
		out, err := exec.Command(sh, "-c", cmd).Output()
		if err != nil {
			t.Fatalf("sh -c %q: %v", cmd, err)
		}
		if string(out) != s {
			t.Errorf("round trip of %q gave %q", s, out)
		}
	}
	// Several words stay several words.
	out, err := exec.Command(sh, "-c", "for a in "+shjoin("a b", "c'd", "")+"; do printf '[%s]' \"$a\"; done").Output()
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "[a b][c'd][]" {
		t.Errorf("word splitting: %q", out)
	}
}

func TestValidators(t *testing.T) {
	type c struct {
		fn   func(string) bool
		in   string
		want bool
	}
	cases := []c{
		{validURL, "https://headscale.example.com", true},
		{validURL, "https://hs.example.com:8443/", true},
		{validURL, "http://192.0.2.1:8080", true},
		{validURL, "https://example.com/path", false},
		{validURL, "https://example.com\n", false},
		{validURL, "https://a.com';id;'", false},
		{validURL, "ftp://example.com", false},
		{validURL, "https://", false},
		{validURL, "https://exa mple.com", false},
		{validURL, "https://example.com:80:80", false},
		{validRepoHost, "music", true},
		{validRepoHost, "lxc-template", true},
		{validRepoHost, "-x", false},
		{validRepoHost, "x-", false},
		{validRepoHost, "Music", false},
		{validRepoHost, "a/b", false},
		{validRepoHost, "a\n", false},
		{validNode, "pve1", true},
		{validNode, "pve-node-2", true},
		{validNode, "pve.lan", false},
		{validNode, "-oProxyCommand=x", false},
		{validNode, "", false},
		{validSSHTarget, "pve1.lan", true},
		{validSSHTarget, "192.0.2.10", true},
		{validSSHTarget, "root@pve", false},
		{validSSHTarget, "-oProxyCommand=id", false},
		{validSSHTarget, "pve:22", false},
		{validSSHTarget, "pve\n", false},
		{validVMID, "100", true},
		{validVMID, "999999999", true},
		{validVMID, "99", false},
		{validVMID, "0100", false},
		{validVMID, "100;id", false},
		{validVMID, "1000000000", false},
		{validVMID, "100\n", false},
		{validApp, "immich", true},
		{validApp, "..", false},
		{validApp, "a/b", false},
		{validNASExport, "/mnt/tank/data", true},
		{validNASExport, "/mnt/../etc", false},
		{validNASExport, "relative", false},
		{validNASServer, "nas.lan", true},
		{validNASServer, "nas lan", false},
		{validNFSOptions, "nfsvers=4,hard,noatime", true},
		{validNFSOptions, "nfsvers=4;id", false},
	}
	for _, tc := range cases {
		if got := tc.fn(tc.in); got != tc.want {
			t.Errorf("validator(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestCtCommandQuoting(t *testing.T) {
	got := ctCommand("105", "nixos-rebuild switch --flake 'github:o/r/abc#music'")
	want := `pct exec 105 -- /run/current-system/sw/bin/bash -lc 'nixos-rebuild switch --flake '\''github:o/r/abc#music'\'''`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
