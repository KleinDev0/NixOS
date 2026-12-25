package main

// Tailnet join with a just-in-time Headscale pre-auth key. Port of
// join_tailnet. Pre-auth keys are short-lived and single-use, so they are
// never stored:
//   - a fresh key is minted on the headscale container (any node)
//   - the Headscale URL is read from that container's runtime env file, so
//     the domain never appears in the repo
//   - the key is pushed as a file (over SSH stdin), used once with
//     `tailscale up --auth-key=file:`, and deleted whether or not it worked

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

var mintCmd = shjoin("headscale", "preauthkeys", "create", "--tags", tailnetTags, "--expiration", preauthKeyTTL)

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
func mintPreauthKey(cl *Cluster) ([]byte, error) {
	hs, err := headscaleCT(cl)
	if err != nil {
		return nil, err
	}
	out, err := cl.ctOutput(hs.VMID, mintCmd+" -o json")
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
	if !isTerminal() {
		return "", errors.New("no terminal to ask for the Headscale URL")
	}
	u, err := readLine("  What is your Headscale URL? For example https://headscale.<your-domain>\n  URL (press Enter to skip joining the tailnet): ")
	if err != nil || u == "" {
		return "", errors.New("no URL given, skipping the tailnet join")
	}
	return u, nil
}

// promptKey: fallback when minting isn't possible. Shows the exact command,
// then reads the key at a hidden prompt.
func promptKey() ([]byte, error) {
	if !isTerminal() {
		return nil, errors.New("no terminal to ask for a key")
	}
	fmt.Fprintf(os.Stderr, `
  Create a key on the Headscale host, then paste it below:

    sudo %s

  (on a Proxmox node: pct exec <headscale-vmid> -- %s/bash -lc '%s')
  The key works once and expires quickly, so create it right before you paste it.
  Press Enter without a key to skip joining the tailnet.
`, mintCmd, nixosBin, mintCmd)
	k, err := readHidden("  Pre-auth key (hidden): ")
	if err != nil {
		return nil, err
	}
	k = bytes.TrimSpace(k)
	if len(k) == 0 {
		return nil, errors.New("no key given, skipping the tailnet join")
	}
	return k, nil
}

// joinTailnet joins the container if it isn't already (force: log out and
// re-register). Never fatal on its own: callers decide.
func joinTailnet(cl *Cluster, vmid string, force bool) error {
	state, name := tsState(cl, vmid)
	if state == "Running" && !force {
		logf("already on the tailnet (%s)", name)
		return nil
	}
	url, err := headscaleURL(cl)
	if err != nil {
		logf("%v", err)
		if url, err = promptURL(); err != nil {
			return err
		}
	}
	// The URL goes into a command inside the container: plain URLs only.
	if !validURL(url) {
		return errors.New("not a plain http(s) URL, refusing to use it")
	}
	logf("minting a single-use pre-auth key (%s, %s) on '%s'", tailnetTags, preauthKeyTTL, headscaleHost)
	key, err := mintPreauthKey(cl)
	if err != nil {
		logf("%v", err)
		if key, err = promptKey(); err != nil {
			return err
		}
	}
	defer wipe(key)

	if err := cl.ctExec(vmid, shjoin("install", "-d", "-m", "0700", "-o", "root", "-g", "root", secretsDirInCT), cmdOpts{}); err != nil {
		return errors.New("creating the secrets dir in the container failed")
	}
	if err := cl.ctPush(vmid, keyFileInCT, bytes.NewReader(key)); err != nil {
		return errors.New("pushing the pre-auth key failed")
	}
	if force {
		logf("logging out of the tailnet first (--force)")
		_ = cl.ctExec(vmid, "tailscale logout", cmdOpts{stderr: io.Discard})
	}
	logf("joining the tailnet")
	// --auth-key=file: keeps the key out of process arguments. --reset avoids
	// "must mention all non-default flags" errors from earlier settings.
	upErr := cl.ctExec(vmid, shjoin("tailscale", "up", "--reset", "--login-server="+url,
		"--auth-key=file:"+keyFileInCT, "--ssh", "--timeout=90s"), cmdOpts{stdout: os.Stderr})

	// The key is spent (or useless) either way.
	_ = cl.ctExec(vmid, shjoin("rm", "-f", keyFileInCT), cmdOpts{})

	state, name = tsState(cl, vmid)
	if upErr != nil || state != "Running" {
		node, _ := cl.nodeOf(vmid)
		return fmt.Errorf("tailnet join failed (state: %s). See: %s pct exec %s -- %s/journalctl -u tailscaled",
			state, cl.sshHint(node, false), vmid, nixosBin)
	}
	logf("joined the tailnet as %s", name)
	return nil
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
	cl, err := a.cluster()
	if err != nil {
		return err
	}
	if host == "" {
		if !isTerminal() {
			return usageErr("join [--force] <host>")
		}
		h, err := a.chooseDeployed(cl, "Which container should join the tailnet?", func(ct CT) string {
			if ct.Status != "running" {
				return ""
			}
			s, n := tsState(cl, ct.VMID)
			if s == "Running" {
				return "on the tailnet as " + n
			}
			return "not on the tailnet (" + s + ")"
		})
		if err != nil || h == "" {
			return err
		}
		host = h
		ct, _, _ := cl.find(host)
		if s, _ := tsState(cl, ct.VMID); s == "Running" {
			force = confirm("  " + host + " is already on the tailnet. Log it out and register it again?")
			if !force {
				return nil
			}
		}
	}
	if err := a.repo.ValidateHost(host); err != nil {
		return err
	}
	ct, err := cl.findRunning(host)
	if err != nil {
		return err
	}
	if err := joinTailnet(cl, ct.VMID, force); err != nil {
		return fmt.Errorf("%s did not join the tailnet: %w", host, err)
	}
	return nil
}

// chooseDeployed: pick a deployed host. Hosts without a running container
// can't be picked. extra adds a status note per running container.
func (a *App) chooseDeployed(cl *Cluster, title string, extra func(CT) string) (string, error) {
	if err := cl.refresh(); err != nil {
		return "", err
	}
	hosts, err := a.repo.Hosts()
	if err != nil {
		return "", err
	}
	var items []item
	for _, h := range hosts {
		ct, ok, err := cl.find(h)
		switch {
		case err != nil:
			items = append(items, item{label: h, detail: err.Error(), disabled: true})
		case !ok:
			items = append(items, item{label: h, detail: "not deployed", disabled: true})
		case ct.Status != "running":
			items = append(items, item{label: h, detail: fmt.Sprintf("container %s on %s (%s)", ct.VMID, ct.Node, ct.Status), disabled: true})
		default:
			d := fmt.Sprintf("container %s on %s (running)", ct.VMID, ct.Node)
			if extra != nil {
				if e := extra(ct); e != "" {
					d += ", " + e
				}
			}
			items = append(items, item{label: h, detail: d})
		}
	}
	i, err := pickOne(title, items, "go back")
	if err != nil || i < 0 {
		return "", err
	}
	return hosts[i], nil
}
