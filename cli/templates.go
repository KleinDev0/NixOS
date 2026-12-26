package main

// Secret templates: secrets/<host>/<service>.env.tmpl and
// secrets/common/<service>.env.tmpl. Each value line is
//
//	KEY={{ pass://<vault>/<item>/<field> }}
//
// and may be preceded by help comments that the prompts for the value show:
//
//	# What: what the value is
//	# Get it: where to find or how to make it
//	#   (lines starting with "#" and two or more spaces continue the one above)
//	# gen: base64-32      (the CLI may offer to generate 32 random bytes)
//	# gen: certs-tab      (it has to match a certificate, so only the Certs tab
//	                       makes it; nobody types or generates it by itself)
//
// Comments never reach pass-cli: rendering uses a comment-free copy.

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

type Field struct {
	Var   string // variable name in the rendered env file
	Name  string // custom field name in the Proton Pass item
	What  string
	GetIt string
	Gen   string // "", genRandom or genCertsTab
}

// The "# gen:" kinds.
const (
	genRandom   = "base64-32"
	genCertsTab = "certs-tab"
)

// CanGenerate: a random value is valid.
func (f Field) CanGenerate() bool { return f.Gen == genRandom }

// FromCertsTab: only the Certs tab can make the value.
func (f Field) FromCertsTab() bool { return f.Gen == genCertsTab }

type Template struct {
	Path    string // absolute
	Rel     string // relative to the repo root
	Service string // <service> of <service>.env.tmpl
	Vault   string
	Item    string
	Fields  []Field
}

func (t *Template) Ref() string { return t.Vault + "/" + t.Item }

var (
	reTmplLine = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)=\{\{ pass://([A-Za-z0-9._-]+)/([A-Za-z0-9._-]+)/([A-Za-z0-9._-]+) \}\}$`)
	reHelpTag  = regexp.MustCompile(`^#[ \t]*(What|Get it|gen):[ \t]*(.*?)[ \t]*$`)
	reHelpCont = regexp.MustCompile(`^#[ \t]{2,}(\S.*?)[ \t]*$`)
)

var genKinds = map[string]bool{genRandom: true, genCertsTab: true}

// parseTemplate parses one template. All references must use the same vault
// and item, and there must be at least one.
func parseTemplate(rd io.Reader, name string) (*Template, error) {
	t := &Template{Rel: name}
	var pending Field
	var last *string // the help text a continuation line extends
	seenVar := map[string]bool{}
	sc := bufio.NewScanner(rd)
	n := 0
	for sc.Scan() {
		n++
		line := sc.Text()
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "":
			pending, last = Field{}, nil
			continue
		case strings.HasPrefix(trimmed, "#"):
			if m := reHelpTag.FindStringSubmatch(trimmed); m != nil {
				switch m[1] {
				case "What":
					pending.What = joinHelp(pending.What, m[2])
					last = &pending.What
				case "Get it":
					pending.GetIt = joinHelp(pending.GetIt, m[2])
					last = &pending.GetIt
				case "gen":
					if !genKinds[m[2]] {
						return nil, fmt.Errorf("%s:%d: unknown gen kind %q (supported: %s, %s)", name, n, m[2], genRandom, genCertsTab)
					}
					pending.Gen = m[2]
					last = nil
				}
			} else if m := reHelpCont.FindStringSubmatch(line); m != nil && last != nil {
				*last = joinHelp(*last, m[1])
			} else {
				last = nil
			}
			continue
		}
		m := reTmplLine.FindStringSubmatch(line)
		if m == nil {
			key, _, _ := strings.Cut(line, "=")
			if !regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`).MatchString(key) {
				key = fmt.Sprintf("line %d", n)
			}
			return nil, fmt.Errorf("%s:%d: %s is not KEY={{ pass://vault/item/field }}", name, n, key)
		}
		if t.Item == "" {
			t.Vault, t.Item = m[2], m[3]
		} else if m[2] != t.Vault || m[3] != t.Item {
			return nil, fmt.Errorf("%s:%d: all references in one template must use the same vault and item", name, n)
		}
		if seenVar[m[1]] {
			return nil, fmt.Errorf("%s:%d: %s appears twice", name, n, m[1])
		}
		seenVar[m[1]] = true
		pending.Var, pending.Name = m[1], m[4]
		t.Fields = append(t.Fields, pending)
		pending, last = Field{}, nil
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(t.Fields) == 0 {
		return nil, fmt.Errorf("%s: no references", name)
	}
	return t, nil
}

func joinHelp(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	return a + " " + b
}

// Stripped is the comment-free template given to pass-cli inject.
func (t *Template) Stripped() []byte {
	var b strings.Builder
	for _, f := range t.Fields {
		fmt.Fprintf(&b, "%s={{ pass://%s/%s/%s }}\n", f.Var, t.Vault, t.Item, f.Name)
	}
	return []byte(b.String())
}

func (r *Repo) loadTemplate(p string) (*Template, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	t, err := parseTemplate(f, r.rel(p))
	if err != nil {
		return nil, err
	}
	t.Path = p
	t.Service = strings.TrimSuffix(filepath.Base(p), ".env.tmpl")
	return t, nil
}

func (r *Repo) templatesIn(dir string) ([]string, error) {
	m, err := filepath.Glob(filepath.Join(r.Root, "secrets", dir, "*.env.tmpl"))
	if err != nil {
		return nil, err
	}
	sort.Strings(m)
	return m, nil
}

// HostTemplates: the host's own templates plus the shared ones in
// secrets/common/. A host template wins over a common one with the same
// service name. "common" gives just the shared ones.
func (r *Repo) HostTemplates(host string) ([]*Template, error) {
	own, err := r.templatesIn(host)
	if err != nil {
		return nil, err
	}
	common, err := r.templatesIn(commonTarget)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []*Template
	for _, p := range append(own, common...) {
		svc := strings.TrimSuffix(filepath.Base(p), ".env.tmpl")
		if seen[svc] {
			continue
		}
		seen[svc] = true
		t, err := r.loadTemplate(p)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

// AllTemplates: every template any host uses, once each (common first).
func (r *Repo) AllTemplates() ([]*Template, error) {
	hosts, err := r.Hosts()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []*Template
	for _, h := range append([]string{commonTarget}, hosts...) {
		ts, err := r.HostTemplates(h)
		if err != nil {
			return nil, err
		}
		for _, t := range ts {
			if !seen[t.Path] {
				seen[t.Path] = true
				out = append(out, t)
			}
		}
	}
	return out, nil
}
