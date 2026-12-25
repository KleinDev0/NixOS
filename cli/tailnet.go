package main

// Tailnet join with a just-in-time Headscale pre-auth key. Port of
// join_tailnet. Pre-auth keys are short-lived and single-use, so they are
// never stored:
//   - a fresh key is minted on the headscale container (any node), before a
//     deploy creates anything, or asked for when that can't work
//   - the Headscale URL is read from that container's runtime env file, so
//     the domain never appears in the repo
//   - the key is pushed as a file (over SSH stdin), used once with
//     `tailscale up --auth-key=file:`, and deleted whether or not it worked

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"strings"

	"github.com/KleinDev0/NixOS/cli/state"
	"github.com/KleinDev0/NixOS/cli/tui"
)

func mintCmd(ttl string) string {
	return shjoin("headscale", "preauthkeys", "create", "--tags", tailnetTags, "--expiration", ttl)
}

// tsState: BackendState and DNSName of the container's tailscaled.
func tsState(cl *Cluster, vmid string) (state, name string) {
	out, err := cl.ctOutput(vmid, "tailscale status --json --peers=false")
	if err != nil {
		return "Unknown", ""
	}
	return parseTSStatus(out)
}

func parseTSStatus(out []byte) (state, name string) {
	var st struct {
		BackendState string
		Self         struct{ DNSName string }
	}
	if json.Unmarshal(out, &st) != nil || st.BackendState == "" {
		return "Unknown", ""
	}
	return printable(st.BackendState), printable(st.Self.DNSName)
}

// headscaleCT: the running headscale container.
func headscaleCT(cl *Cluster) (CT, error) {
	ct, ok, err := cl.find(headscaleHost)
	if err != nil {
		return CT{}, err
	}
	if !ok {
		return CT{}, fmt.Errorf("no '%s' container in the cluster", headscaleHost)
	}
	running, err := cl.ctRunning(ct.VMID)
	if err != nil {
		return CT{}, err
	}
	if !running {
		return CT{}, fmt.Errorf("'%s' (%s) is not running", headscaleHost, ct.VMID)
	}
	return ct, nil
}

// headscaleURL: from the headscale container's runtime config.
func headscaleURL(cl *Cluster) (string, error) {
	hs, err := headscaleCT(cl)
	if err != nil {
		return "", err
	}
	out, err := cl.ctOutput(hs.VMID, "sed -n "+shq("s/^"+headscaleURLVar+"=//p")+" "+headscaleEnvCT)
	url, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if err != nil || url == "" {
		return "", fmt.Errorf("%s not found in %s on '%s'", headscaleURLVar, headscaleEnvCT, headscaleHost)
	}
	return strings.TrimSpace(url), nil
}

// mintPreauthKey: a fresh single-use tagged key, minted on the headscale
// container. It only travels through a pipe into memory.
func mintPreauthKey(cl *Cluster, ttl string) ([]byte, error) {
	hs, err := headscaleCT(cl)
	if err != nil {
		return nil, err
	}
	out, err := cl.ctOutput(hs.VMID, mintCmd(ttl)+" -o json")
	defer wipe(out)
	if err != nil {
		return nil, fmt.Errorf("headscale preauthkeys create failed on %s", hs.VMID)
	}
	return parseMintedKey(out)
}

func parseMintedKey(out []byte) ([]byte, error) {
	var r struct {
		Key string `json:"key"`
	}
	if json.Unmarshal(out, &r) != nil || r.Key == "" {
		return nil, errors.New("no key in headscale's reply")
	}
	if strings.ContainsAny(r.Key, " \t\r\n") {
		return nil, errors.New("unexpected key format in headscale's reply")
	}
	return []byte(r.Key), nil
}

// promptURL: fallback when the URL can't be read from the headscale container.
func promptURL() (string, error) {
	u, err := askUser(state.Prompt{
		Title: "Headscale URL",
		Help: "The Headscale address couldn't be read from the headscale container (" + headscaleURLVar + " in " + headscaleEnvCT + ").\n" +
			"Type the address your containers use to reach Headscale, for example https://headscale.<your-domain>.\n" +
			"It is the same value as " + headscaleURLVar + " in the headscale item in Proton Pass. It isn't secret and is only passed\n" +
			"to tailscale up as --login-server. Leave it empty to skip joining the tailnet; you can join later.",
		Optional: true,
	})
	if err != nil {
		return "", err
	}
	if u == "" {
		return "", errors.New("no URL given, skipping the tailnet join")
	}
	return u, nil
}

// promptKey: fallback when minting isn't possible. why says so. Shows the
// exact command, then reads the key at a hidden prompt.
func promptKey(host, why, ttl string) ([]byte, error) {
	help := fmt.Sprintf(`%s
Create a key on the Headscale server your URL leads to, then paste it below:

  sudo %s

The key works once and expires after %s, so create it right before you paste it.
It is tagged %s, so the container joins with only that tag's access. nixlxc
keeps it in memory, uses it once in the container, then deletes it there.
Press Enter without a key to leave %s off the tailnet for now.`, why, mintCmd(ttl), ttl, tailnetTags, host)
	k, err := askUser(state.Prompt{Title: "Tailnet key for " + host, Help: help, Hidden: true, Optional: true})
	if err != nil {
		return nil, err
	}
	k = strings.TrimSpace(k)
	if k == "" {
		return nil, errors.New("no key was given")
	}
	return []byte(k), nil
}

// tailnetPass: what a container needs to join, held only in memory.
type tailnetPass struct {
	url string
	key []byte
	err error // why there is none
}

// sameHeadscale: whether url leads to the headscale container, told by the
// server's public key. Unknown when either doesn't answer.
func sameHeadscale(cl *Cluster, vmid, url string) state.Tri {
	ask := func(base string) string {
		out, err := cl.ctOutput(vmid, shjoin("curl", "-fsS", "--max-time", "15", strings.TrimRight(base, "/")+"/key?v=138"))
		var r struct {
			PublicKey string `json:"publicKey"`
		}
		if err != nil || json.Unmarshal(out, &r) != nil {
			return ""
		}
		return r.PublicKey
	}
	here, there := ask("http://127.0.0.1:8080"), ask(url)
	if here == "" || there == "" {
		return state.Unknown
	}
	return triOf(here == there)
}

// getTailnetPass finds the Headscale URL and a single-use key for the host.
// The key is minted on the headscale container, or asked for when there is
// none or the URL leads to another server, which wouldn't know the key.
// savedURL is tried when the URL can't be read from the container.
func getTailnetPass(cl *Cluster, host, ttl string, savedURL func() string) tailnetPass {
	fail := func(err error) tailnetPass { return tailnetPass{err: err} }
	url, err := headscaleURL(cl)
	if err != nil && savedURL != nil {
		url = savedURL()
	}
	if url == "" {
		logf("%v", err)
		if url, err = promptURL(); err != nil {
			return fail(err)
		}
	}
	// The URL goes into a command inside the container: plain URLs only.
	if !validURL(url) {
		return fail(errors.New("the Headscale URL is not a plain http(s) URL, refusing to use it"))
	}
	why := ""
	if hs, err := headscaleCT(cl); err != nil {
		why = sentence(err.Error()) + " So a key can't be made automatically."
	} else {
		switch sameHeadscale(cl, hs.VMID, url) {
		case state.No:
			why = fmt.Sprintf("Your Headscale URL leads to a different Headscale server than container %s on %s. A key made in the container would be refused there (\"invalid pre auth key\").", hs.VMID, hs.Node)
		case state.Unknown:
			warnf("the Headscale URL doesn't answer from the headscale container yet, so joining may fail. Check its resource in Pangolin")
		}
	}
	if why == "" {
		logf("minting a single-use tailnet key for %s (%s, %s) on '%s'", host, tailnetTags, ttl, headscaleHost)
		key, err := mintPreauthKey(cl, ttl)
		if err == nil {
			return tailnetPass{url: url, key: key}
		}
		why = sentence(err.Error())
	}
	key, err := promptKey(host, why, ttl)
	if err != nil {
		return fail(err)
	}
	return tailnetPass{url: url, key: key}
}

// joinTailnet joins the container with tp if it isn't already (force: log
// out and re-register). Never fatal on its own: callers decide.
func joinTailnet(cl *Cluster, vmid, name string, force bool, tp tailnetPass) error {
	defer wipe(tp.key)
	if tp.err != nil {
		return tp.err
	}
	if err := cl.ctExec(vmid, shjoin("install", "-d", "-m", "0700", "-o", "root", "-g", "root", secretsDirInCT), cmdOpts{}); err != nil {
		return errors.New("creating the secrets dir in the container failed")
	}
	if err := cl.ctPush(vmid, keyFileInCT, bytes.NewReader(tp.key)); err != nil {
		return errors.New("pushing the pre-auth key failed")
	}
	if force {
		logf("logging out of the tailnet first (--force)")
		_ = cl.ctExec(vmid, "tailscale logout", cmdOpts{stderr: io.Discard})
	}
	logf("joining the tailnet")
	// --auth-key=file: keeps the key out of process arguments. --reset avoids
	// "must mention all non-default flags" errors from earlier settings.
	var said bytes.Buffer
	upErr := cl.ctExec(vmid, shjoin("tailscale", "up", "--reset", "--login-server="+tp.url,
		"--auth-key=file:"+keyFileInCT, "--hostname="+name, "--ssh", "--timeout=90s"), cmdOpts{stdout: rawOut(), stderr: io.MultiWriter(&said, rawOut())})

	// The key is spent (or useless) either way.
	_ = cl.ctExec(vmid, shjoin("rm", "-f", keyFileInCT), cmdOpts{atExit: true})
	if errors.Is(upErr, errCancelled) {
		return upErr
	}

	st, dnsName := tsState(cl, vmid)
	if upErr != nil || st != "Running" {
		if strings.Contains(said.String(), "invalid pre auth key") {
			return errors.New("the Headscale server at your URL doesn't know this key: it was made on another server, or mistyped")
		}
		if l := lastLine(said.String()); l != "" {
			return fmt.Errorf("tailscale said: %s", l)
		}
		node, _ := cl.nodeOf(vmid)
		return fmt.Errorf("tailnet join failed (state: %s). See: %s pct exec %s -- %s/journalctl -u tailscaled",
			st, cl.sshHint(node, false), vmid, nixosBin)
	}
	logf("joined the tailnet as %s", dnsName)
	return nil
}

// PlanJoin: join a running container to the tailnet (force: log out and
// register again).
func (b *backend) PlanJoin(ctx context.Context, host string, force bool) (state.Plan, error) {
	p := state.Plan{Title: "Join " + host + " to the tailnet"}
	if err := b.repo.ValidateHost(host); err != nil {
		return p, err
	}
	conf, err := b.repo.LoadConf(host)
	if err != nil {
		return p, err
	}
	if conf["TAILNET"] != "yes" {
		p.Blockers = append(p.Blockers, fmt.Sprintf("%s is set to stay off the tailnet. Include it first: press t on the Hosts tab, or set TAILNET=yes in hosts/%s/container.conf.", host, host))
		return p, nil
	}
	cl, err := b.cluster(ctx)
	if err != nil {
		return p, err
	}
	ct, blocker, err := runningCT(ctx, cl, host)
	if err != nil || blocker != "" {
		if blocker != "" {
			p.Blockers = append(p.Blockers, blocker)
		}
		return p, err
	}
	var out bytes.Buffer
	_ = cl.run(ct.Node, ctCommand(ct.VMID, "tailscale status --json --peers=false"), cmdOpts{ctx: ctx, stdout: &out, stderr: io.Discard})
	st, name := parseTSStatus(out.Bytes())
	if st == "Running" && !force {
		p.Summary = fmt.Sprintf("%s is already on the tailnet as %s, so there is nothing to do. Use the forced variant to log it out and register it again.", host, name)
		return p, nil
	}
	p.Summary = "Registers the container with Headscale using a single-use key that is minted right now and deleted after use. Safe to repeat."
	if force && st == "Running" {
		p.Title = "Register " + host + " with the tailnet again"
		p.Steps = append(p.Steps, state.PlanStep{Target: host, Action: "Log out of the tailnet", Detail: "Its current tailnet identity (" + name + ") is dropped first."})
	}
	hs, ok, ferr := cl.index().Find(headscaleHost)
	switch {
	case ferr != nil:
		p.Warnings = append(p.Warnings, sentence(ferr.Error())+" You'll be asked for a key instead.")
	case !ok || hs.Status != "running":
		p.Warnings = append(p.Warnings, "The headscale container isn't running, so you'll be asked for a key instead.")
	default:
		p.Steps = append(p.Steps,
			state.PlanStep{Target: headscaleHost, Action: "Read the Headscale URL", Detail: "From " + headscaleEnvCT + " in the headscale container. If it can't be read, you'll be asked for it."},
			state.PlanStep{Target: headscaleHost, Action: "Mint a single-use pre-auth key", Detail: fmt.Sprintf("Tagged %s, valid for %s. If the URL leads to another Headscale server, or minting fails, you'll be asked for a key.", tailnetTags, preauthKeyTTL)})
	}
	p.Steps = append(p.Steps, state.PlanStep{Target: host, Action: "Join the tailnet", Detail: "Runs tailscale up with the key from a file, then deletes the file."})
	vmid := ct.VMID
	p.Run = b.runner(func(ctx context.Context) error {
		stepf("Joining %s to the tailnet", host)
		if err := joinTailnet(cl, vmid, tailnetName(host, conf), force, getTailnetPass(cl, host, preauthKeyTTL, nil)); err != nil {
			if errors.Is(err, errCancelled) {
				return err
			}
			return fmt.Errorf("%s did not join the tailnet: %w", host, err)
		}
		return nil
	})
	return p, nil
}

// runningCT: the host's container, which must exist and be running. A
// blocker says why it can't be used.
func runningCT(ctx context.Context, cl *Cluster, host string) (CT, string, error) {
	if err := cl.refreshCtx(ctx); err != nil {
		return CT{}, "", err
	}
	ct, ok, err := cl.index().Find(host)
	switch {
	case err != nil:
		return CT{}, sentence(err.Error()) + " Remove the extra containers in Proxmox first.", nil
	case !ok:
		return CT{}, fmt.Sprintf("%s is not deployed. Deploy it first.", host), nil
	case ct.Status != "running":
		return CT{}, fmt.Sprintf("%s's container %s on %s is %s. Start it first.", host, ct.VMID, ct.Node, ct.Status), nil
	}
	return ct, "", nil
}

// cmdJoin: nixlxc join [--force] <host>
func (a *App) cmdJoin(args []string) error {
	force := false
	host := ""
	for _, x := range args {
		switch {
		case x == "--force":
			force = true
		case strings.HasPrefix(x, "-") || host != "":
			return usageErr("join [--force] <host>")
		default:
			host = x
		}
	}
	if host == "" {
		if !dashboardPossible() {
			return usageErr("join [--force] <host>")
		}
		return a.dashboard(tui.TabHosts)
	}
	if err := a.repo.ValidateHost(host); err != nil {
		return err
	}
	if _, err := a.config(); err != nil {
		return err
	}
	p, err := a.b.PlanJoin(context.Background(), host, force)
	if err != nil {
		return err
	}
	if p.Run == nil && len(p.Blockers) == 0 {
		logf("%s", p.Summary)
		return nil
	}
	return a.runPlan(p, false)
}
