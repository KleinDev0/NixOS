package main

// state.TLSBackend: how far the internal CA's setup is, and a plan for each
// step of it. The deploy and update steps are the ordinary plans.

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/KleinDev0/NixOS/cli/state"
)

const (
	// The root key's own vault. The access tokens nixlxc is given reach only
	// the other one, so everyday use can't read it.
	rootVault    = "NixlxcRootCA"
	rootItem     = "internal-ca-root"
	rootKeyField = "ROOT_KEY_B64"
	intKeyField  = "INTERMEDIATE_KEY_B64"
	caKeysSvc    = "step-ca-keys" // secrets/ca/step-ca-keys.env.tmpl
	mainBranch   = "main"
	domainVar    = "HEADSCALE_DNS_BASE_DOMAIN"
)

var _ state.TLSBackend = (*backend)(nil)

func rootTemplate() *Template {
	return &Template{Rel: tlsDir, Vault: rootVault, Item: rootItem, Fields: []Field{{Var: rootKeyField, Name: rootKeyField}}}
}

func (r *Repo) readCert(file string) (*x509.Certificate, error) {
	b, err := os.ReadFile(filepath.Join(r.Root, filepath.FromSlash(file)))
	if err != nil {
		return nil, err
	}
	c, err := parseCertPEM(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return c, nil
}

// readCA: the public certificates, nil when they have not been made.
func (r *Repo) readCA() (root, inter *x509.Certificate, err error) {
	root, err = r.readCert(rootPEMFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	inter, err = r.readCert(intermediateFile)
	return root, inter, err
}

// published: the certificates on the origin's main branch are the ones here. It
// compares with what git last fetched, after trying to fetch.
func (r *Repo) published(ctx context.Context) state.Tri {
	// Not longer than this: the rest of the tab waits for it.
	r.fetchOrigin(ctx, mainBranch)
	for _, f := range []string{rootPEMFile, rootDERFile, intermediateFile} {
		want, err := r.git(ctx, "hash-object", "--", f)
		if err != nil {
			return state.Unknown
		}
		got, err := r.git(ctx, "rev-parse", "--verify", "--quiet", "origin/"+mainBranch+":"+f)
		if errors.Is(err, errCancelled) {
			return state.Unknown
		}
		if err != nil || got != want {
			return state.No
		}
	}
	return state.Yes
}

func (b *backend) TLS(ctx context.Context) (state.TLSSnapshot, error) {
	snap := state.TLSSnapshot{At: time.Now()}
	s, err := b.repo.tlsSettings()
	if err != nil {
		return snap, err
	}
	from, err := b.repo.source()
	if err != nil {
		return snap, err
	}
	if snap.CertURL, err = b.repo.rawURL(rootDERFile); err != nil {
		return snap, err
	}
	if snap.PEMURL, err = b.repo.rawURL(rootPEMFile); err != nil {
		return snap, err
	}
	snap.Domain = s.Domain
	root, inter, err := b.repo.readCA()
	if err != nil {
		return snap, err
	}
	add := func(id state.TLSStepID, title string, done state.Tri, note string) {
		waits := false
		for _, st := range snap.Steps {
			// Names can be done any time, and every service on its own.
			if st.Done != state.Yes && st.ID != state.TLSNames && !strings.HasPrefix(string(st.ID), state.TLSServicePrefix) {
				waits = true
			}
		}
		snap.Steps = append(snap.Steps, state.TLSStep{ID: id, Title: title, Done: done, Note: note, Waits: waits && done != state.Yes})
	}

	keys, keysNote := state.No, "Not made yet."
	if root != nil {
		snap.Fingerprint, snap.RootExpires, snap.IntermediateExpires = sha256Of(root), root.NotAfter, inter.NotAfter
		snap.RenewIntermediate = time.Until(inter.NotAfter) < intermediateRenewBefore
		if err := checkCA(root, inter, s.Domain, time.Now()); err != nil {
			keysNote = sentence(err.Error())
		} else {
			keys, keysNote = state.Yes, "The root is good until "+root.NotAfter.Format("2 January 2006")+", the intermediate until "+inter.NotAfter.Format("2 January 2006")+"."
		}
		snap.Published = b.repo.published(ctx)
	}

	// The rest is on Proxmox. Without a login the local steps still show.
	network, networkNote := state.Unknown, "Not checked."
	var rerr error
	c, err := b.sdn(ctx)
	if err == nil {
		var st *sdnState
		if st, err = readSDN(ctx, c, s); err == nil {
			switch {
			case st.applied:
				network, networkNote = state.Yes, "Up on "+strings.Join(st.nodes, " and ")+"."
			case len(st.blockers) > 0:
				network, networkNote = state.No, st.blockers[0]
			case len(st.changes) == 0:
				network, networkNote = state.No, "Made, but not active on every node."
			default:
				network, networkNote = state.No, "Not made yet."
			}
		}
	}
	rerr = err
	add(state.TLSNetwork, "Create the certificate network", network, networkNote)
	add(state.TLSKeys, "Make the root certificate", keys, keysNote)
	switch snap.Published {
	case state.Yes:
		add(state.TLSPublish, "Put it on "+from.place(), state.Yes, "The hosts and your devices can get it.")
	default:
		note := "The hosts update from " + from.place() + ", and your devices download it there."
		if root == nil {
			note = "After it is made."
		}
		add(state.TLSPublish, "Put it on "+from.place(), state.No, note)
	}

	caDone, caNote := state.Unknown, "Not checked."
	namesDone, namesNote := state.Unknown, "Not checked."
	type svc struct {
		done state.Tri
		note string
		exp  time.Time
	}
	svcs := map[string]svc{}
	if rerr == nil {
		var cl *Cluster
		if cl, rerr = b.cluster(ctx); rerr == nil {
			rerr = cl.refreshCtx(ctx)
		}
		if rerr == nil {
			caDone, caNote, rerr = b.caState(ctx, cl)
			for _, h := range s.serviceHosts() {
				name, err := b.repo.serviceName(s, h)
				if err != nil {
					return snap, err
				}
				d, n, exp, suffix, err := b.serviceState(ctx, cl, h, name)
				if err != nil && rerr == nil {
					rerr = err
				}
				svcs[h] = svc{d, n, exp}
				if suffix != "" && namesDone != state.No {
					if suffix == s.Domain {
						namesDone, namesNote = state.Yes, "The tailnet's names end in ."+s.Domain+"."
					} else {
						namesDone, namesNote = state.No, "The tailnet's names don't end in ."+s.Domain+" yet, so the services' addresses lead nowhere."
					}
				}
			}
		}
	}
	add(state.TLSCA, "Set up the CA container", caDone, caNote)
	add(state.TLSNames, "Use ."+s.Domain+" on the tailnet", namesDone, namesNote)
	for _, h := range s.serviceHosts() {
		name, err := b.repo.serviceName(s, h)
		if err != nil {
			return snap, err
		}
		v, ok := svcs[h]
		if !ok {
			v = svc{done: state.Unknown, note: "Not checked."}
		}
		add(state.TLSStepID(state.TLSServicePrefix+h), "Turn on HTTPS for "+h, v.done, v.note)
		snap.Services = append(snap.Services, state.TLSService{Host: h, URL: "https://" + name, Expires: v.exp})
	}
	return snap, rerr
}

// unreachable: err means that a command did not get to run in a container (no
// login to its node, or no connection), so it says nothing about the container.
func unreachable(err error) bool {
	var ee interface{ ExitCode() int }
	return err != nil && (!errors.As(err, &ee) || ee.ExitCode() == 255 || ee.ExitCode() < 0)
}

// reachError: err, saying which node it was about.
func reachError(ct CT, err error) error {
	var ln *state.LoginNeeded
	if errors.Is(err, state.ErrCancelled) || errors.As(err, &ln) {
		return err
	}
	return fmt.Errorf("no command could be run in container %s on %s: %w", ct.VMID, ct.Node, err)
}

const notReached = "Not checked: its node could not be reached."

// printCACert: the certificate the CA in the container signs with.
const printCACert = `cat "$(sed -n 's/^ *"crt": "\(.*\)",$/\1/p' /etc/smallstep/ca.json)"`

const hostsMark = "--hosts"

// unknownToCA: the first service name that the CA's /etc/hosts doesn't lead to
// the right address, or "". The CA checks a name by connecting to it.
func (r *Repo) unknownToCA(hosts []byte) string {
	s, err := r.tlsSettings()
	if err != nil {
		return ""
	}
	known := map[string]bool{}
	for _, l := range strings.Split(string(hosts), "\n") {
		if f := strings.Fields(l); len(f) > 1 {
			for _, n := range f[1:] {
				known[f[0]+" "+n] = true
			}
		}
	}
	for _, h := range s.serviceHosts() {
		if name, err := r.serviceName(s, h); err == nil && !known[s.Addresses[h]+" "+name] {
			return name
		}
	}
	return ""
}

// caHasRepoCert: the CA container was built with the repo's intermediate.
func (r *Repo) caHasRepoCert(ctx context.Context, cl *Cluster, ct CT) (bool, error) {
	want, err := r.readCert(intermediateFile)
	if err != nil {
		return false, err
	}
	var out bytes.Buffer
	err = cl.run(ct.Node, ctCommand(ct.VMID, printCACert), cmdOpts{ctx: ctx, stdout: &out, stderr: io.Discard})
	if unreachable(err) {
		return false, reachError(ct, err)
	}
	have, _ := parseCertPEM(out.Bytes())
	return have != nil && have.Equal(want), nil
}

// checkCAKey: the rendered key belongs to the repo's intermediate. With any
// other one the CA doesn't start. Errors never quote the value.
func (r *Repo) checkCAKey(envFile string) error {
	inter, err := r.readCert(intermediateFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	data, err := os.ReadFile(envFile)
	defer wipe(data)
	if err != nil {
		return err
	}
	for _, l := range strings.Split(string(data), "\n") {
		v, ok := strings.CutPrefix(l, intKeyField+"=")
		if !ok {
			continue
		}
		k, err := decodeKey(v)
		if err != nil {
			return fmt.Errorf("%s: %w. Renew the intermediate certificate on the Certs tab (i)", intKeyField, err)
		}
		if !k.PublicKey.Equal(inter.PublicKey) {
			return fmt.Errorf("the key in Proton Pass does not belong to %s, so the CA would not start. If the certificates were renewed on another machine, pull them first. Otherwise renew the intermediate on the Certs tab (i)", intermediateFile)
		}
		return nil
	}
	return fmt.Errorf("%s is missing from the CA's secrets", intKeyField)
}

func (b *backend) caState(ctx context.Context, cl *Cluster) (state.Tri, string, error) {
	ct, ok, err := cl.index().Find(caHost)
	switch {
	case err != nil:
		return state.No, sentence(err.Error()), nil
	case !ok:
		return state.No, "Not deployed yet.", nil
	case ct.Status != "running":
		return state.No, "Its container " + ct.VMID + " is not running.", nil
	}
	want := ""
	if b.repo.tlsReady() {
		if h, err := b.repo.git(ctx, "hash-object", "--", intermediateFile); err == nil {
			want = h
		}
	}
	// It runs, and with the intermediate that is in the repo now.
	var out bytes.Buffer
	err = cl.run(ct.Node, ctCommand(ct.VMID, "systemctl is-active --quiet step-ca && "+printCACert+" && echo "+hostsMark+" && cat /etc/hosts"), cmdOpts{ctx: ctx, stdout: &out, stderr: io.Discard})
	if unreachable(err) {
		return state.Unknown, notReached, reachError(ct, err)
	}
	if err != nil {
		return state.No, "Container " + ct.VMID + " runs, but the CA in it does not. Doing this step again updates it.", nil
	}
	certText, hosts, _ := bytes.Cut(out.Bytes(), []byte(hostsMark+"\n"))
	have, _ := parseCertPEM(certText)
	inter, _ := b.repo.readCert(intermediateFile)
	if want == "" || have == nil || inter == nil || !have.Equal(inter) {
		return state.No, "It still uses an older certificate. Doing this step again updates it.", nil
	}
	if name := b.repo.unknownToCA(hosts); name != "" {
		return state.No, "It doesn't know " + name + " yet, so it can't give it a certificate. Doing this step again updates it.", nil
	}
	return state.Yes, "Running in container " + ct.VMID + " on " + ct.Node + ".", nil
}

// serviceState: whether the host has a certificate from this CA. suffix is
// the tailnet's domain as the host sees it, "" when unknown.
func (b *backend) serviceState(ctx context.Context, cl *Cluster, host, name string) (done state.Tri, note string, exp time.Time, suffix string, err error) {
	ct, ok, err := cl.index().Find(host)
	switch {
	case err != nil:
		return state.No, sentence(err.Error()), exp, "", nil
	case !ok:
		return state.No, "Not deployed yet. Deploying it on the Hosts tab turns HTTPS on too.", exp, "", nil
	case ct.Status != "running":
		return state.Unknown, "Its container is not running.", exp, "", nil
	}
	var ts bytes.Buffer
	if cl.run(ct.Node, ctCommand(ct.VMID, "tailscale status --json --peers=false"), cmdOpts{ctx: ctx, stdout: &ts, stderr: io.Discard}) == nil {
		_, dns := parseTSStatus(ts.Bytes())
		_, suffix, _ = strings.Cut(strings.TrimSuffix(dns, "."), ".")
	}
	var out bytes.Buffer
	err = cl.run(ct.Node, ctCommand(ct.VMID, "systemctl is-active --quiet caddy || exit 3; cat /var/lib/caddy/.local/share/caddy/certificates/*/"+name+"/"+name+".crt"), cmdOpts{ctx: ctx, stdout: &out, stderr: io.Discard})
	if unreachable(err) {
		return state.Unknown, notReached, exp, suffix, reachError(ct, err)
	}
	var ee interface{ ExitCode() int }
	if errors.As(err, &ee) && ee.ExitCode() == 3 {
		return state.No, "Not on yet. HTTP works as before.", exp, suffix, nil
	}
	leaf := firstCert(out.Bytes())
	inter, _ := b.repo.readCert(intermediateFile)
	switch {
	case leaf == nil:
		return state.No, "HTTPS is on, but it has no certificate yet. It keeps asking the CA for one.", exp, suffix, nil
	case inter == nil || leaf.CheckSignatureFrom(inter) != nil:
		return state.No, "Its certificate is from an older CA. It gets a new one when it is updated.", leaf.NotAfter, suffix, nil
	case time.Now().After(leaf.NotAfter):
		return state.No, "Its certificate has expired. Check that the CA is running.", leaf.NotAfter, suffix, nil
	}
	return state.Yes, "Its certificate is good until " + leaf.NotAfter.Format("2 January 2006") + " and renews itself.", leaf.NotAfter, suffix, nil
}

// firstCert: the first certificate of a PEM chain, or nil.
func firstCert(b []byte) *x509.Certificate {
	const end = "-----END CERTIFICATE-----"
	i := bytes.Index(b, []byte(end))
	if i < 0 {
		return nil
	}
	c, _ := parseCertPEM(append(bytes.TrimSpace(b[:i+len(end)]), '\n'))
	return c
}

func (b *backend) PlanTLS(ctx context.Context, step state.TLSStepID) (state.Plan, error) {
	s, err := b.repo.tlsSettings()
	if err != nil {
		return state.Plan{}, err
	}
	switch step {
	case state.TLSNetwork:
		return b.planNetwork(ctx, s)
	case state.TLSKeys:
		return b.planKeys(s, false)
	case state.TLSPublish:
		return b.planPublish(ctx)
	case state.TLSNames:
		return b.planNames(ctx, s)
	}
	host := strings.TrimPrefix(string(step), state.TLSServicePrefix)
	if step == state.TLSCA {
		host = caHost
	} else if host == string(step) || !contains(s.serviceHosts(), host) {
		return state.Plan{}, fmt.Errorf("unknown step %q", printable(string(step)))
	}
	if !b.repo.tlsReady() {
		return state.Plan{Title: "Set up " + host, Blockers: []string{"Make the root certificate first."}}, nil
	}
	cl, err := b.cluster(ctx)
	if err != nil {
		return state.Plan{}, err
	}
	if err := cl.refreshCtx(ctx); err != nil {
		return state.Plan{}, err
	}
	_, deployed, err := cl.index().Find(host)
	if err != nil {
		return state.Plan{}, err
	}
	if deployed {
		// The CA gets its key as well: a new intermediate comes with a new one.
		return b.planUpdate(ctx, host, host == caHost)
	}
	return b.PlanDeploy(ctx, []string{host}, cl.entry())
}

// joinPlans: one plan that runs a and then c.
func joinPlans(title, summary string, a, c state.Plan) state.Plan {
	p := state.Plan{Title: title, Summary: summary,
		Steps:    append(append([]state.PlanStep(nil), a.Steps...), c.Steps...),
		Warnings: append(append([]string(nil), a.Warnings...), c.Warnings...),
		Blockers: append(append([]string(nil), a.Blockers...), c.Blockers...)}
	p.NeedsRole = a.NeedsRole
	if c.NeedsRole == state.Editor || p.NeedsRole == state.NoRole {
		p.NeedsRole = c.NeedsRole
	}
	if len(p.Blockers) > 0 || a.Run == nil || c.Run == nil {
		return p
	}
	p.Run = func(ctx context.Context, pr state.Progress) error {
		if err := a.Run(ctx, pr); err != nil {
			return err
		}
		return c.Run(ctx, pr)
	}
	return p
}

func (b *backend) PlanRenewIntermediate(ctx context.Context) (state.Plan, error) {
	s, err := b.repo.tlsSettings()
	if err != nil {
		return state.Plan{}, err
	}
	return b.planKeys(s, true)
}

// planKeys makes the root and the intermediate, or with renew only a new
// intermediate under the same root.
func (b *backend) planKeys(s *tlsSettings, renew bool) (state.Plan, error) {
	root, inter, err := b.repo.readCA()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return state.Plan{}, err
	}
	p := state.Plan{Title: "Make the root certificate", NeedsRole: state.Editor,
		Summary: "Makes the keys on this machine, in memory, and stores them in Proton Pass. Only the public certificates are written to the repo."}
	if renew {
		p.Title = "Renew the intermediate certificate"
		p.Summary = "Your devices keep working: they trust the root, which stays the same."
		if root == nil {
			p.Blockers = append(p.Blockers, "There is no root certificate yet. Make it first.")
			return p, nil
		}
		if err := checkCA(root, root, s.Domain, time.Now()); err != nil {
			p.Blockers = append(p.Blockers, sentence(err.Error())+" Make a new root instead.")
			return p, nil
		}
		p.Steps = append(p.Steps, state.PlanStep{Target: "Proton Pass", Action: "Read the root key", Detail: "From the vault " + rootVault + ". It stays in memory."})
	} else {
		if root != nil && inter != nil && checkCA(root, inter, s.Domain, time.Now()) == nil {
			p.NeedsRole, p.Summary = state.NoRole, "Nothing to do: the certificates are there and good."
			return p, nil
		}
		if root != nil {
			p.Warnings = append(p.Warnings, "This replaces the root certificate. Every device that trusts the old one needs the new one.")
		}
		p.Steps = append(p.Steps, state.PlanStep{Target: "Proton Pass", Action: "Store a new root key", Destructive: root != nil,
			Detail: "In a vault of its own, " + rootVault + ", which the access tokens for deploys can't read. It never goes to a server."})
	}
	p.Steps = append(p.Steps,
		state.PlanStep{Target: "Proton Pass", Action: "Store a new intermediate key", Detail: "In " + passVault + ", from where the CA container gets it."},
		state.PlanStep{Target: "The repo", Action: "Write and commit the public certificates", Detail: "In " + tlsDir + "/. They hold the domain ." + s.Domain + " and dates, and nothing about you."})
	p.Warnings = append(p.Warnings, "This needs the browser login to Proton Pass: an access token reaches only one vault.")
	t, err := b.intermediateTemplate()
	if err != nil {
		return p, err
	}
	p.Run = b.runner(func(ctx context.Context) error { return b.makeKeys(ctx, s, t, renew) })
	return p, nil
}

func (b *backend) intermediateTemplate() (*Template, error) {
	ts, err := b.repo.HostTemplates(caHost)
	if err != nil {
		return nil, err
	}
	for _, t := range ts {
		if t.Service == caKeysSvc && len(t.Fields) == 1 && t.Fields[0].Name == intKeyField {
			return t, nil
		}
	}
	return nil, fmt.Errorf("secrets/%s/%s.env.tmpl is missing or has other fields than %s", caHost, caKeysSvc, intKeyField)
}

func (b *backend) makeKeys(ctx context.Context, s *tlsSettings, t *Template, renew bool) error {
	b.passMu.Lock()
	defer b.passMu.Unlock()
	p, err := b.session(state.Editor)
	if err != nil {
		return err
	}
	now := time.Now()
	k := &caKeys{}
	rt := rootTemplate()
	if renew {
		stepf("Reading the root key")
		if k.rootCert, err = b.repo.readCert(rootPEMFile); err != nil {
			return err
		}
		v := p.readField(rootVault, rootItem, rootKeyField)
		if v == "" {
			return b.sessionEnded(p, fmt.Errorf("the root key can't be read from %s/%s. Log in to Proton Pass with the browser, which reaches every vault", rootVault, rootItem))
		}
		if k.rootKey, err = decodeKey(v); err != nil {
			return err
		}
		if !k.rootKey.PublicKey.Equal(k.rootCert.PublicKey) {
			return fmt.Errorf("the root key in Proton Pass does not belong to %s", rootPEMFile)
		}
		if k.intKey, k.intCert, err = newIntermediate(s.Domain, now, k.rootKey, k.rootCert); err != nil {
			return err
		}
	} else {
		stepf("Making the keys")
		if k, err = newCAKeys(s.Domain, now); err != nil {
			return err
		}
		if err := checkCA(k.rootCert, k.intCert, s.Domain, now); err != nil {
			return err
		}
		stepf("Storing the root key in Proton Pass")
		if err := p.ensureVault(rootVault); err != nil {
			return b.sessionEnded(p, err)
		}
		if err := storeKey(p, rt, k.rootKey); err != nil {
			return b.sessionEnded(p, err)
		}
	}
	stepf("Storing the intermediate key in Proton Pass")
	if err := storeKey(p, t, k.intKey); err != nil {
		return b.sessionEnded(p, err)
	}

	stepf("Writing the public certificates")
	files := []struct {
		name string
		data []byte
	}{{intermediateFile, certPEM(k.intCert)}, {rootDERFile, k.rootCert.Raw}, {rootPEMFile, certPEM(k.rootCert)}}
	var names []string
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(b.repo.Root, filepath.FromSlash(f.name)), f.data, 0o644); err != nil {
			return err
		}
		names = append(names, f.name)
	}
	logf("root certificate, SHA-256: %s", sha256Of(k.rootCert))
	msg := "certs: new root and intermediate certificate"
	if renew {
		msg = "certs: new intermediate certificate"
	}
	if problem := b.repo.commitFiles(ctx, msg, names...); problem != "" {
		warnf("%s", problem)
	}
	return nil
}

// ensureVault creates the vault unless there is one with that name.
func (p *PassSession) ensureVault(name string) error {
	out, err := p.jsonOut("vault", "list", "--output", "json")
	if err != nil {
		return errors.New("listing the vaults in Proton Pass failed")
	}
	if shareIDFromVaults(out, name) != "" {
		return nil
	}
	if err := p.cmd([]string{"vault", "create", "--name", name}, cmdOpts{stdout: io.Discard, stderr: io.Discard}); err != nil {
		if errors.Is(err, errCancelled) {
			return err
		}
		return fmt.Errorf("creating the vault %s in Proton Pass failed. An access token can't do that: log in with the browser instead", name)
	}
	logf("created the vault %s", name)
	return nil
}

// planPublish pushes the certificates to the branch hosts and devices read.
func (b *backend) planPublish(ctx context.Context) (state.Plan, error) {
	from, err := b.repo.source()
	if err != nil {
		return state.Plan{}, err
	}
	p := state.Plan{Title: "Put the root certificate on " + from.place(),
		Summary: "Everyone who can read the repo sees it. The certificate is made to be shared: it can't sign anything."}
	if !b.repo.tlsReady() {
		p.Blockers = append(p.Blockers, "Make the root certificate first.")
		return p, nil
	}
	if b.repo.published(ctx) == state.Yes {
		p.Summary = "Nothing to do: it is there."
		return p, nil
	}
	branch, err := b.repo.git(ctx, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return p, errors.New("no branch is checked out")
	}
	if branch != mainBranch {
		p.Blockers = append(p.Blockers, fmt.Sprintf("This checkout is on the branch %s, but hosts and devices read %s. Merge %s into %s and switch to it first.", branch, mainBranch, branch, mainBranch))
		return p, nil
	}
	if out, err := b.repo.git(ctx, "status", "--porcelain", "--", tlsDir); err != nil || out != "" {
		p.Blockers = append(p.Blockers, "The certificates are not committed yet. Commit "+tlsDir+"/ first.")
		return p, nil
	}
	ahead, _ := b.repo.git(ctx, "log", "--format=%h %s", "origin/"+mainBranch+"..HEAD")
	p.Steps = append(p.Steps, state.PlanStep{Target: from.place(), Action: "Push " + mainBranch, Detail: "These commits: " + strings.ReplaceAll(ahead, "\n", "; ") + "."})
	p.Warnings = append(p.Warnings, "Every host takes this over in its next nightly upgrade.")
	p.Run = b.runner(func(ctx context.Context) error {
		stepf("Pushing")
		if problem := b.repo.push(ctx); problem != "" {
			return errors.New(problem)
		}
		return nil
	})
	return p, nil
}

// checkSendable: every value the templates need is there, except the one that
// is about to be set. Otherwise the change would be saved and never sent.
func (b *backend) checkSendable(ctx context.Context, ts []*Template, except string) error {
	return withOp(ctx, nil, nil, func() error {
		b.passMu.Lock()
		defer b.passMu.Unlock()
		p, err := b.session(state.Viewer)
		if err != nil {
			return err
		}
		as, err := auditAll(p, ts, func() error { return nil })
		if err != nil {
			return b.sessionEnded(p, err)
		}
		for _, a := range as {
			if a.state == stDuplicate {
				return fmt.Errorf("several items in Proton Pass are called %s, so nothing was changed. Delete the extras first", a.t.Ref())
			}
			for _, n := range a.need {
				if n != except {
					return fmt.Errorf("%s has no value for %s, so the secrets can't be sent and nothing was changed. Fill it in on the Secrets tab first", a.t.Ref(), n)
				}
			}
		}
		return nil
	})
}

// planNames sets Headscale's domain to the certificates' one.
func (b *backend) planNames(ctx context.Context, s *tlsSettings) (state.Plan, error) {
	rot, err := b.PlanRotate(ctx, headscaleHost)
	if err != nil {
		return rot, err
	}
	ts, err := b.repo.HostTemplates(headscaleHost)
	if err != nil {
		return rot, err
	}
	var t *Template
	for _, x := range ts {
		for _, f := range x.Fields {
			if f.Name == domainVar {
				t = x
			}
		}
	}
	if t == nil {
		return rot, fmt.Errorf("no template of %s has %s", headscaleHost, domainVar)
	}
	// Storing an item keeps only the fields its template has.
	lost := ""
	unsure := "If the item in Proton Pass has fields this checkout doesn't know, this stops before anything is changed: saving would delete them."
	if b.Session() != state.NoRole {
		if err := b.checkExtraFields(t); errors.Is(err, errExtraFields) {
			lost, unsure = sentence(err.Error()), ""
		} else if err == nil {
			unsure = ""
		}
	}
	set := state.Plan{NeedsRole: state.Editor,
		Steps:    []state.PlanStep{{Target: "Proton Pass", Action: "Set " + domainVar + " to " + s.Domain, Detail: "In " + t.Ref() + ". The old value is replaced.", Destructive: true}},
		Warnings: []string{"Full tailnet names on this Headscale change to <name>." + s.Domain + ". Bookmarks and apps that use the old full names stop working; short names like http://music-01 keep working."},
		Run: func(ctx context.Context, _ state.Progress) error {
			if err := b.checkSendable(ctx, ts, domainVar); err != nil {
				return err
			}
			_, err := b.saveSecret(ctx, true, state.SecretWrite{Vault: t.Vault, Item: t.Item, Fields: map[string]state.FieldInput{domainVar: {Value: s.Domain}}})
			return err
		}}
	if lost != "" {
		set.Blockers = append(set.Blockers, lost)
	}
	if unsure != "" {
		set.Warnings = append(set.Warnings, unsure)
	}
	return joinPlans("Use ."+s.Domain+" on the tailnet", "Changes the domain of this Headscale and restarts it. Machines stay joined.", set, rot), nil
}
