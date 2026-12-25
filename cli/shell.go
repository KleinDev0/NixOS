package main

// POSIX shell quoting for commands run over SSH, and strict validation of
// every value that comes from config or the network before it is used.

import (
	"regexp"
	"strings"
)

var safeShellWord = regexp.MustCompile(`^[A-Za-z0-9@%+=:,./_-]+$`)

// shq quotes s as one POSIX shell word. Words made only of safe characters
// are left bare (easier to read in logs); everything else is single-quoted,
// where an embedded single quote closes the quoting, adds an escaped quote
// and reopens it. Inside single quotes nothing is special, so
// $(), backticks, newlines, globs and spaces are all literal.
func shq(s string) string {
	if safeShellWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// shjoin quotes every argument and joins them into one command line.
func shjoin(args ...string) string {
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = shq(a)
	}
	return strings.Join(q, " ")
}

// Go's regexp $ matches only at the very end of the text, so a trailing
// newline never sneaks through.
var (
	reRepoHost  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	reNode      = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	reSSHTarget = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]{0,251}[A-Za-z0-9])?$`)
	reVMID      = regexp.MustCompile(`^[1-9][0-9]{2,8}$`)
	reURL       = regexp.MustCompile(`^https?://[A-Za-z0-9.-]+(:[0-9]+)?/?$`)
	reApp       = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	reNASServer = regexp.MustCompile(`^[A-Za-z0-9.:-]+$`)
	reNASExport = regexp.MustCompile(`^/[A-Za-z0-9._/-]+$`)
	reNFSOpts   = regexp.MustCompile(`^[A-Za-z0-9=,._-]+$`)
)

func validRepoHost(s string) bool  { return reRepoHost.MatchString(s) }
func validNode(s string) bool      { return reNode.MatchString(s) }
func validSSHTarget(s string) bool { return reSSHTarget.MatchString(s) }
func validVMID(s string) bool      { return reVMID.MatchString(s) }
func validURL(s string) bool       { return reURL.MatchString(s) }
func validApp(s string) bool       { return reApp.MatchString(s) && !strings.Contains(s, "..") }
func validNASServer(s string) bool { return reNASServer.MatchString(s) }
func validNASExport(s string) bool {
	return reNASExport.MatchString(s) && !strings.Contains(s, "..")
}
func validNFSOptions(s string) bool { return reNFSOpts.MatchString(s) }

// printable strips control characters from text that came from elsewhere
// (cluster JSON, remote output) before it is shown on the terminal.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}
