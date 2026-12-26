package main

// rotate, status and nas.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/KleinDev0/NixOS/cli/state"
	"github.com/KleinDev0/NixOS/cli/tui"
)

// unitsForService: systemd units that read <service>.env.
func unitsForService(svc string) []string {
	return []string{svc + ".service"}
}

// PlanRotate: re-render a host's secrets, push them, restart the services
// that read them (systemd only reads an EnvironmentFile at unit start), and
// verify the admin key.
func (b *backend) PlanRotate(ctx context.Context, host string) (state.Plan, error) {
	p := state.Plan{Title: "Send " + host + "'s secrets again",
		Summary: "Replaces the container's secrets with those in Proton Pass and restarts the services that read them."}
	if err := b.repo.ValidateHost(host); err != nil {
		return p, err
	}
	ts, err := b.repo.HostTemplates(host)
	if err != nil {
		return p, err
	}
	if len(ts) == 0 {
		p.Blockers = append(p.Blockers, host+" has no secret templates, so there is nothing to send.")
		return p, nil
	}
	cl, err := b.cluster(ctx)
	if err != nil {
		return p, err
	}
	ct, blocker, err := runningCT(ctx, cl, host)
	if err != nil {
		return p, err
	}
	if blocker != "" {
		p.Blockers = append(p.Blockers, blocker)
		return p, nil
	}
	if host == caHost && b.repo.tlsReady() {
		if same, err := b.repo.caHasRepoCert(ctx, cl, ct); err != nil {
			return p, err
		} else if !same {
			p.Blockers = append(p.Blockers, "The certificate in this repo is not the one the container uses, and the key in Proton Pass belongs to only one of them. Update ca instead (u): that sends both.")
			return p, nil
		}
	}
	p.NeedsRole = state.Viewer
	p.Steps = append(p.Steps, state.PlanStep{Target: "Proton Pass", Action: "Read the secrets of " + host})
	for _, t := range ts {
		p.Steps = append(p.Steps, state.PlanStep{Target: host, Action: "Replace " + t.Service + ".env",
			Detail: fmt.Sprintf("In %s of container %s on %s, readable by root only.", secretsDirInCT, ct.VMID, ct.Node)})
	}
	for _, t := range ts {
		for _, u := range unitsForService(t.Service) {
			p.Steps = append(p.Steps, state.PlanStep{Target: host, Action: "Restart " + u, Detail: "So it reads the new values."})
		}
	}
	p.Steps = append(p.Steps, state.PlanStep{Target: host, Action: "Check the admin SSH key is installed"})
	vmid := ct.VMID
	p.Run = b.runner(func(ctx context.Context) error {
		logf("%s is container %s on %s", host, ct.VMID, ct.Node)
		rs, err := newRenderSet()
		if err != nil {
			return err
		}
		defer rs.Close()
		stepf("Reading the secrets from Proton Pass")
		if err := b.renderHosts(rs, []string{host}); err != nil {
			return err
		}
		stepf("Sending the secrets to %s", host)
		if err := pushSecrets(cl, rs, host, vmid); err != nil {
			return err
		}
		if err := useNewSecrets(cl, rs, host, vmid); err != nil {
			return err
		}
		logf("done: rotated %s on %s (container %s)", strings.Join(rs.svcs[host], " "), host, vmid)
		return nil
	})
	return p, nil
}

// useNewSecrets restarts what reads the host's secrets, after they were
// pushed, and checks that the admin key got installed.
func useNewSecrets(cl *Cluster, rs *renderSet, host, vmid string) error {
	for _, svc := range rs.svcs[host] {
		for _, unit := range unitsForService(svc) {
			logf("restarting %s", unit)
			if err := cl.ctExec(vmid, shjoin("systemctl", "restart", unit), cmdOpts{}); err != nil {
				if errors.Is(err, errCancelled) {
					return err
				}
				return fmt.Errorf("restart of %s failed (journalctl -u %s in the container)", unit, unit)
			}
		}
	}
	if err := installAdminSSH(cl, vmid); err != nil {
		return fmt.Errorf("the admin SSH key is not installed on %s (journalctl -u %s in the container). SSH logins will be refused until it is", host, adminSSHSvc)
	}
	return nil
}

// cmdRotate: nixlxc rotate <host>
func (a *App) cmdRotate(args []string) error {
	if len(args) > 1 || (len(args) == 1 && strings.HasPrefix(args[0], "-")) {
		return usageErr("rotate <host>")
	}
	if len(args) == 0 {
		if !dashboardPossible() {
			return usageErr("rotate <host>")
		}
		return a.dashboard(tui.TabHosts)
	}
	host := args[0]
	if err := a.repo.ValidateHost(host); err != nil {
		return err
	}
	if _, err := a.config(); err != nil {
		return err
	}
	p, err := a.b.PlanRotate(context.Background(), host)
	if err != nil {
		return err
	}
	return a.runPlan(p, false)
}

// cmdStatus: every deployable host's container across the cluster.
func (a *App) cmdStatus(args []string) error {
	if len(args) > 0 {
		return usageErr("status")
	}
	cfg, err := a.config()
	if err != nil {
		return err
	}
	snap, err := a.b.Cluster(context.Background())
	var ae *state.APIError
	if errors.As(err, &ae) {
		// The API is configured and failed. There is no fallback to SSH;
		// say what is wrong, and how to get a working token.
		fmt.Fprintf(os.Stderr, "\n%s\n", wrap("The cluster could not be read through the Proxmox API. To read it over SSH instead, remove the PVE_API_TOKEN_ID and PVE_API_TOKEN_SECRET lines from "+settingsPathForMsg()+".", "  ", 76))
		if ae.Kind == state.APIUnauthorized || ae.Kind == state.APIForbidden || ae.Kind == state.APIUntrusted {
			fmt.Fprintf(os.Stderr, "\n  For how to create the token and pin the certificate, run: nixlxc help api\n")
		}
		return err
	}
	if err != nil {
		return err
	}
	printCluster(os.Stderr, snap)
	if len(cfg.NASPaths) > 0 {
		if apps, err := a.repo.NASApps(); err == nil {
			warnUnusedNASPaths(cfg, apps)
		}
	}
	return nil
}

// --- NAS ----------------------------------------------------------------------

// cmdNAS: nixlxc nas [--check]: show, or install, mount and mark every NAS
// dataset on every online node.
func (a *App) cmdNAS(args []string) error {
	check := false
	switch {
	case len(args) == 0:
	case len(args) == 1 && args[0] == "--check":
		check = true
	default:
		return usageErr("nas [--check]")
	}
	apps, err := a.repo.NASApps()
	if err != nil {
		return err
	}
	if len(apps) == 0 {
		return fmt.Errorf("no host uses a %s/<app> mount (MPn= in hosts/*/container.conf)", nasRoot)
	}
	cfg, err := a.config()
	if err != nil {
		return err
	}
	if !cfg.hasNAS() {
		return fmt.Errorf("the NAS address and export base path are not set yet. Set them on the Settings tab of the dashboard (nixlxc setup)")
	}
	ctx := context.Background()
	snap, err := a.b.NAS(ctx)
	if err != nil {
		return err
	}
	printNAS(os.Stderr, snap)
	warnUnusedNASPaths(cfg, apps)
	if check {
		return nil
	}
	p, w, err := planNAS(snap, nil)
	if err != nil {
		return err
	}
	if len(p.Blockers) == 0 && len(p.Steps) > 0 {
		p.Run = a.b.runner(func(ctx context.Context) error { return a.b.runNAS(ctx, w) })
	}
	if p.Run == nil && len(p.Blockers) == 0 {
		logf("%s", p.Summary)
		return nil
	}
	return a.runPlan(p, isTerminal())
}

// --- settings helpers ---------------------------------------------------------

// hostFromURL: the host of a pasted web address ("https://nas.lan:8443/ui"
// gives "nas.lan"). nixlxc only speaks SSH and NFS, so the scheme, port and
// path of a web interface mean nothing to it. ok is false for anything that
// isn't an http(s) URL.
func hostFromURL(v string) (host string, ok bool) {
	low := strings.ToLower(v)
	switch {
	case strings.HasPrefix(low, "https://"):
		v = v[len("https://"):]
	case strings.HasPrefix(low, "http://"):
		v = v[len("http://"):]
	default:
		return "", false
	}
	v, _, _ = strings.Cut(v, "/")
	if strings.HasPrefix(v, "[") { // [IPv6]:port
		if end := strings.Index(v, "]"); end > 0 {
			return v[1:end], true
		}
	}
	if strings.Count(v, ":") == 1 {
		v, _, _ = strings.Cut(v, ":")
	}
	return v, true
}

func indent(s, pre string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = pre + l
	}
	return strings.Join(lines, "\n")
}

// warnUnusedNASPaths: overrides for apps no host uses are kept, but said.
func warnUnusedNASPaths(cfg *Config, apps []string) {
	for _, k := range cfg.unusedNASPaths(apps) {
		warnf("%s in your settings is for an app no host uses (NAS apps: %s), so it's ignored", k, strings.Join(apps, " "))
	}
}

// --- update -------------------------------------------------------------------

// PlanUpdate brings a running container up to date with the repo: it adds
// the mount points container.conf has and the container lacks (which takes a
// restart), makes the Proxmox Console open a shell, and switches it to the
// host's current configuration. Size, network and secrets are left alone, except
// that the CA gets its key again when its certificate changes.
func (b *backend) PlanUpdate(ctx context.Context, host string) (state.Plan, error) {
	return b.planUpdate(ctx, host, false)
}

// planUpdate: sendSecrets also sends the host's secrets, before the switch:
// the CA doesn't start with a key that belongs to another certificate, and a
// service that doesn't start fails the switch.
func (b *backend) planUpdate(ctx context.Context, host string, sendSecrets bool) (state.Plan, error) {
	p := state.Plan{Title: "Update " + host,
		Summary: "Switches the container to this repo's configuration and adds missing mount points. Only services that changed are restarted. Data and secrets stay as they are."}
	if err := b.repo.ValidateHost(host); err != nil {
		return p, err
	}
	conf, err := b.repo.LoadConf(host)
	if err != nil {
		return p, err
	}
	cfg, _, err := b.config()
	if err != nil {
		return p, err
	}
	cl, err := b.cluster(ctx)
	if err != nil {
		return p, err
	}
	ct, blocker, err := runningCT(ctx, cl, host)
	if err != nil {
		return p, err
	}
	if blocker != "" {
		p.Blockers = append(p.Blockers, blocker)
		return p, nil
	}
	if host == caHost && b.repo.tlsReady() && !sendSecrets {
		same, err := b.repo.caHasRepoCert(ctx, cl, ct)
		if err != nil {
			return p, err
		}
		sendSecrets = !same
	}
	if offline(conf) {
		if err := requireCmds("nix", "nix-store", "tar"); err != nil {
			return p, err
		}
		p.Steps = append(p.Steps, offlineBuildStep(host))
	}
	if sendSecrets {
		p.NeedsRole = state.Viewer
		p.Summary = "Switches the container to this repo's configuration and sends its secrets. Its data stays as it is."
		p.Steps = append(p.Steps, state.PlanStep{Target: "Proton Pass", Action: "Read the secrets of " + host})
	}
	store, err := findBackupStore(ctx, cl, ct.Node)
	if err != nil {
		return p, err
	}
	if store != nil {
		p.Steps = append(p.Steps, state.PlanStep{Target: host, Action: "Back up the container",
			Detail: fmt.Sprintf("To %s on %s (%d GB free), without the NAS folders. The newest %d are kept; restore one in Proxmox under Backup.", store.name, ct.Node, store.free/1e9, backupsKept)})
	} else {
		p.Warnings = append(p.Warnings, "No storage on "+ct.Node+" takes backups, so none is made. To get one, allow the content type Backup on a storage in Proxmox (Datacenter, Storage).")
	}
	out, err := cl.ctConfigJSON(ctx, ct.Node, ct.VMID)
	if err != nil {
		return p, err
	}
	have, err := parseCTMountPoints(out)
	if err != nil {
		return p, err
	}
	var set []string
	for i, k := range []string{"MP0", "MP1", "MP2", "MP3"} {
		if conf[k] == "" {
			continue
		}
		src, _, _ := strings.Cut(conf[k], ",")
		mp := fmt.Sprintf("mp%d", i)
		switch cur, taken := have[mp]; {
		case cur == src:
			continue
		case taken:
			p.Blockers = append(p.Blockers, fmt.Sprintf("Container %s already uses %s for %s, but the repo wants %s there. Sort that out in Proxmox first.", ct.VMID, mp, cur, src))
			continue
		}
		set = append(set, "--"+mp, conf[k])
		p.Steps = append(p.Steps, state.PlanStep{Target: host, Action: "Add the mount " + src, Detail: "To container " + ct.VMID + " on " + ct.Node + ", as " + mp + "."})
	}
	var nicSet []string
	if nic, err := b.repo.certNIC(host); err != nil {
		return p, err
	} else if nic != "" {
		s, _ := b.repo.tlsSettings()
		var blocker string
		if nicSet, blocker, err = planNIC(nic, out, ct.VMID); err != nil {
			return p, err
		}
		if blocker != "" {
			p.Blockers = append(p.Blockers, blocker)
		}
		if len(nicSet) > 0 {
			if ok, err := hasBridge(ctx, cl, ct.Node, s.Bridge); err != nil {
				return p, err
			} else if !ok {
				p.Blockers = append(p.Blockers, noCertNetwork(host, ct.Node, s.Bridge))
			}
			p.Steps = append(p.Steps, state.PlanStep{Target: host, Action: "Add the certificate network", Detail: "A second network card on " + s.Bridge + ", which has no internet. No restart is needed."})
		}
	}
	console, err := needsConsoleMode(out)
	if err != nil {
		return p, err
	}
	if console {
		p.Steps = append(p.Steps, state.PlanStep{Target: host, Action: "Make the Proxmox Console open a shell", Detail: "Sets the console mode of container " + ct.VMID + " to " + consoleMode + ". No restart is needed."})
	}
	nas, err := nasPreflight(ctx, cl, cfg, ct.Node, host, conf)
	if err != nil {
		return p, err
	}
	p.Blockers = append(p.Blockers, nas...)
	if len(set) > 0 {
		p.Steps = append(p.Steps, state.PlanStep{Target: host, Action: "Restart the container", Detail: "Needed for a new mount. Its services are down for a moment."})
	}
	src, err := decideRebuildSource(ctx, b.repo, []string{host})
	if err != nil {
		return p, err
	}
	if w := unpushedWarning(src); w != "" {
		p.Warnings = append(p.Warnings, w)
	}
	if sendSecrets {
		p.Steps = append(p.Steps, state.PlanStep{Target: host, Action: "Replace its secrets", Detail: "In " + secretsDirInCT + ", readable by root only. The services that read them are restarted after the switch."})
	}
	if offline(conf) {
		p.Steps = append(p.Steps, offlineSwitchStep(host))
	} else {
		p.Steps = append(p.Steps, rebuildSteps(host, src)...)
	}
	if len(p.Blockers) > 0 {
		return p, nil
	}
	p.Run = b.runner(func(ctx context.Context) error {
		// What can fail without the container comes first.
		systems, err := buildOffline(b.repo, cl, src, ct.Node, []string{host}, map[string]ContainerConf{host: conf})
		if err != nil {
			return fmt.Errorf("%w. Nothing was changed", err)
		}
		var rs *renderSet
		if sendSecrets {
			if rs, err = newRenderSet(); err != nil {
				return err
			}
			defer rs.Close()
			stepf("Reading the secrets from Proton Pass")
			if err := b.renderHosts(rs, []string{host}); err != nil {
				return err
			}
		}
		if store != nil {
			stepf("Backing up %s", host)
			if err := backupCT(cl, store, ct.Node, ct.VMID); err != nil {
				if errors.Is(err, errCancelled) {
					return err
				}
				return fmt.Errorf("%s: the backup failed (%w), so nothing was changed. See the output above", host, err)
			}
		}
		if len(set) > 0 {
			stepf("Adding the mounts and restarting %s", host)
			if err := cl.run(ct.Node, shjoin(append([]string{"pct", "set", ct.VMID}, set...)...), cmdOpts{}); err != nil {
				return fmt.Errorf("%s: adding the mounts failed: %w", host, err)
			}
			if err := cl.run(ct.Node, shjoin("pct", "reboot", ct.VMID), cmdOpts{}); err != nil {
				return fmt.Errorf("%s: the mounts are added, but the restart failed: %w. Restart container %s in Proxmox, then update again", host, err, ct.VMID)
			}
			if err := waitRunning(cl, ct.Node, ct.VMID); err != nil {
				return err
			}
			if err := waitReady(cl, ct.VMID, conf); err != nil {
				return err
			}
		}
		if len(nicSet) > 0 {
			stepf("Adding the certificate network to %s", host)
			if err := cl.run(ct.Node, shjoin(append([]string{"pct", "set", ct.VMID}, nicSet...)...), cmdOpts{}); err != nil {
				return fmt.Errorf("%s: adding the certificate network failed: %w", host, err)
			}
		}
		if console {
			stepf("Setting the console mode of %s", host)
			if err := cl.run(ct.Node, shjoin("pct", "set", ct.VMID, "--cmode", consoleMode), cmdOpts{}); err != nil {
				return fmt.Errorf("%s: setting the console mode failed: %w", host, err)
			}
		}
		if sendSecrets {
			stepf("Sending the secrets to %s", host)
			if err := pushSecrets(cl, rs, host, ct.VMID); err != nil {
				return err
			}
		}
		stepf("Switching %s to the new configuration", host)
		if err := switchCT(b.repo, cl, src, host, ct.VMID, conf, systems[host]); err != nil {
			if errors.Is(err, errCancelled) {
				return err
			}
			return fmt.Errorf("%s: the rebuild failed (%w). See the output above. The container is still running", host, err)
		}
		if sendSecrets {
			if err := useNewSecrets(cl, rs, host, ct.VMID); err != nil {
				return err
			}
		}
		logf("%s is up to date", host)
		return nil
	})
	return p, nil
}

// rebuildCT copies the checkout in when it is built from there, and switches
// the container to it.
func rebuildCT(r *Repo, cl *Cluster, src rebuildSource, host, vmid string) error {
	if src.mode == "local" {
		if err := pushCheckout(r, cl, vmid, src.rev); err != nil {
			return err
		}
	}
	ref := src.flakeBase + "#" + host
	logf("%s: nixos-rebuild switch --flake %s (this can take a while)", host, ref)
	if err := cl.ctExec(vmid, "nixos-rebuild switch --flake "+shq(ref)+" 2>&1", cmdOpts{stdout: rawOut()}); err != nil {
		return err
	}
	// The new host name only counts after a restart otherwise: until then the
	// container goes by the base image's name, lxc-template.
	_ = cl.ctExec(vmid, "hostname -F /etc/hostname", cmdOpts{stderr: io.Discard})
	return nil
}

// cmdUpdate: nixlxc update <host>
func (a *App) cmdUpdate(args []string) error {
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		return usageErr("update <host>")
	}
	if err := a.repo.ValidateHost(args[0]); err != nil {
		return err
	}
	if _, err := a.config(); err != nil {
		return err
	}
	p, err := a.b.PlanUpdate(context.Background(), args[0])
	if err != nil {
		return err
	}
	return a.runPlan(p, true)
}
