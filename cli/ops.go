package main

// rotate, status, nas and setup.

import (
	"fmt"
	"os"
	"strings"
)

// unitsForService: systemd units that read <service>.env.
func unitsForService(svc string) []string {
	return []string{svc + ".service"}
}

// cmdRotate: re-render a host's secrets, push them, restart the services
// that read them (systemd only reads an EnvironmentFile at unit start), and
// verify the admin key.
func (a *App) cmdRotate(args []string) error {
	if len(args) > 1 || (len(args) == 1 && strings.HasPrefix(args[0], "-")) {
		return usageErr("rotate <host>")
	}
	cl, err := a.cluster()
	if err != nil {
		return err
	}
	host := ""
	if len(args) == 1 {
		host = args[0]
	} else {
		if !isTerminal() {
			return usageErr("rotate <host>")
		}
		if host, err = a.chooseDeployed(cl, "Which container should get its secrets sent again?", nil); err != nil || host == "" {
			return err
		}
	}
	if err := a.repo.ValidateHost(host); err != nil {
		return err
	}
	ts, err := a.repo.HostTemplates(host)
	if err != nil {
		return err
	}
	if len(ts) == 0 {
		return fmt.Errorf("nothing to rotate: %s has no secret templates", host)
	}
	ct, err := cl.findRunning(host)
	if err != nil {
		return fmt.Errorf("%v (pct push needs it running)", err)
	}
	logf("%s is container %s on %s", host, ct.VMID, ct.Node)
	var svcs []string
	for _, t := range ts {
		svcs = append(svcs, t.Service)
	}
	if isTerminal() && len(args) == 0 {
		if !confirm(fmt.Sprintf("  Fetch the secrets for %s from Proton Pass, send them to %s and restart those services?", strings.Join(svcs, ", "), host)) {
			logf("cancelled")
			return nil
		}
	}

	p, err := passLogin("viewer")
	if err != nil {
		return err
	}
	defer p.Close()
	if err := p.renderHost(a.repo, host); err != nil {
		return err
	}
	if err := requireAdminRendered(p, host); err != nil {
		return err
	}
	if err := a.pushSecrets(cl, p, host, ct.VMID); err != nil {
		return err
	}
	for _, svc := range p.rendered[host] {
		for _, unit := range unitsForService(svc) {
			logf("restarting %s", unit)
			if err := cl.ctExec(ct.VMID, shjoin("systemctl", "restart", unit), cmdOpts{}); err != nil {
				return fmt.Errorf("restart of %s failed (journalctl -u %s in the container)", unit, unit)
			}
		}
	}
	if err := installAdminSSH(cl, ct.VMID); err != nil {
		return fmt.Errorf("the admin SSH key is not installed on %s (journalctl -u %s in the container). SSH logins will be refused until it is", host, adminSSHSvc)
	}
	logf("done: rotated %s on %s (container %s)", strings.Join(p.rendered[host], " "), host, ct.VMID)
	return nil
}

// cmdStatus: every deployable host's container across the cluster.
func (a *App) cmdStatus(args []string) error {
	if len(args) > 0 {
		return usageErr("status")
	}
	cl, err := a.cluster()
	if err != nil {
		return err
	}
	if err := cl.refresh(); err != nil {
		return err
	}
	nodes, err := cl.nodes()
	if err != nil {
		return err
	}
	hosts, err := a.repo.Hosts()
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "\n  Nodes:")
	for _, n := range nodes {
		s := "online"
		if !n.Online {
			s = "OFFLINE"
		}
		e := ""
		if n.Name == cl.entryNode {
			e = ", entry"
		}
		fmt.Fprintf(os.Stderr, "  %s (%s%s)", n.Name, s, e)
	}
	fmt.Fprintf(os.Stderr, "\n\n    %-12s %-10s %-10s %s\n", "Host", "Container", "Node", "State")
	for _, h := range hosts {
		ct, ok, err := cl.find(h)
		switch {
		case err != nil:
			fmt.Fprintf(os.Stderr, "    %-12s %s\n", h, err)
		case !ok:
			fmt.Fprintf(os.Stderr, "    %-12s %-10s %-10s %s\n", h, "-", "-", "not deployed")
		default:
			fmt.Fprintf(os.Stderr, "    %-12s %-10s %-10s %s\n", h, ct.VMID, ct.Node, ct.Status)
		}
	}
	fmt.Fprintln(os.Stderr)
	if cfg, err := a.config(); err == nil && len(cfg.NASPaths) > 0 {
		if apps, err := a.repo.NASApps(); err == nil {
			warnUnusedNASPaths(cfg, apps)
		}
	}
	return nil
}

// --- NAS ----------------------------------------------------------------------

// nasPayload: the bash script run on each node (port of setup-nas.sh's
// node_payload). Values are validated by the caller and quoted with shq.
func nasPayload(check bool, cfg *Config, apps []string) string {
	// apps and whats are parallel arrays: whats[i] is the NFS source of
	// apps[i] (its override, or <base>/<app>). Every element is quoted.
	q := make([]string, len(apps))
	w := make([]string, len(apps))
	for i, a := range apps {
		q[i] = shq(a)
		p, _ := cfg.NASExport(a)
		w[i] = shq(cfg.NASServer + ":" + p)
	}
	chk := "0"
	if check {
		chk = "1"
	}
	head := fmt.Sprintf("set -euo pipefail\ncheck=%s\nroot=%s\nmarker=%s\nopts=%s\napps=(%s)\nwhats=(%s)\n",
		chk, shq(nasRoot), shq(nasMarker), shq(cfg.NFSOptions), strings.Join(q, " "), strings.Join(w, " "))
	return head + `units=()
changed=()
if [[ $check == 0 ]]; then
  command -v mount.nfs >/dev/null || { echo "  mount.nfs missing on $(hostname -s): apt install nfs-common" >&2; exit 1; }
  install -d -m 0755 "$root"
  for i in "${!apps[@]}"; do
    app=${apps[$i]}
    what=${whats[$i]}
    where="$root/$app"
    unit=$(systemd-escape -p --suffix=mount "$where")
    install -d -m 0755 "$where"
    cat >"/etc/systemd/system/$unit.new" <<UNIT
# Managed by nixos-configs (nixlxc nas). Re-run it instead of editing.
[Unit]
Description=NAS dataset $app
Wants=network-online.target
After=network-online.target
# Mount before Proxmox starts guests at boot. Ordering only: if the NAS is
# down, guests still start and the app refuses to run (marker missing).
Before=pve-guests.service

[Mount]
What=$what
Where=$where
Type=nfs
Options=$opts,_netdev
TimeoutSec=30

[Install]
WantedBy=remote-fs.target
UNIT
    # Remember which units changed (e.g. a new NAS address), so a mount that is
    # already up gets remounted with the new settings. A plain start won't.
    if cmp -s "/etc/systemd/system/$unit.new" "/etc/systemd/system/$unit"; then
      rm -f "/etc/systemd/system/$unit.new"
    else
      mv -f "/etc/systemd/system/$unit.new" "/etc/systemd/system/$unit"
      changed+=("$unit")
    fi
    units+=("$unit")
  done
  systemctl daemon-reload
  for unit in "${units[@]}"; do
    systemctl enable "$unit" >/dev/null 2>&1 || true
    if [[ " ${changed[*]-} " == *" $unit "* ]] && systemctl is-active --quiet "$unit"; then
      # Unmount + mount with the new unit. Fails (and says so) if a running
      # container holds it: stop that container first, then re-run.
      systemctl restart "$unit" 2>/dev/null \
        || echo "    $unit: changed but still in use with the OLD settings. Stop the container using it, then re-run" >&2
    else
      systemctl start "$unit" 2>/dev/null || true
    fi
  done
fi
for i in "${!apps[@]}"; do
  app=${apps[$i]}
  where="$root/$app"
  if mountpoint -q "$where"; then
    if [[ -e "$where/$marker" ]]; then s="mounted, marker OK"
    # The marker path on the NAS itself (the export path), not the node's.
    else s="mounted, NO MARKER: on the NAS run: touch ${whats[$i]#*:}/$marker (already there? check the share's Mapall)"; fi
  else
    s="NOT MOUNTED (journalctl -u $(systemd-escape -p --suffix=mount "$where"))"
  fi
  printf '    %-14s %s\n' "$app" "$s"
done
`
}

// cmdNAS: nixlxc nas [--check]: mount every NAS dataset on every online node.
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
		if !isTerminal() {
			return fmt.Errorf("NAS_SERVER / NAS_EXPORT_BASE are not set (run nixlxc setup)")
		}
		logf("the NAS address isn't set yet, so let's add it to your settings")
		if err := a.cmdSetup(nil); err != nil {
			return err
		}
		if cfg, err = a.config(); err != nil || !cfg.hasNAS() {
			return fmt.Errorf("NAS_SERVER / NAS_EXPORT_BASE are not set (run nixlxc setup)")
		}
	}
	cl, err := a.cluster()
	if err != nil {
		return err
	}
	nodes, err := cl.nodes()
	if err != nil {
		return err
	}
	var online, offline []string
	for _, n := range nodes {
		if n.Online {
			online = append(online, n.Name)
		} else {
			offline = append(offline, n.Name)
		}
	}
	if len(online) == 0 {
		return fmt.Errorf("no online nodes found")
	}
	mode := ""
	if check {
		mode = "  (check only)"
	}
	logf("NAS datasets (NFS options %s):", cfg.NFSOptions)
	for _, app := range apps {
		p, custom := cfg.NASExport(app)
		kind := "default"
		if custom {
			kind = "custom"
		}
		logf("    %-12s %s:%s  (%s)", app, cfg.NASServer, p, kind)
	}
	warnUnusedNASPaths(cfg, apps)
	logf("nodes: %s%s", strings.Join(online, " "), mode)
	if !check && isTerminal() && len(args) == 0 {
		fmt.Fprintf(os.Stderr, "\n  This writes one systemd mount unit per dataset to /etc/systemd/system on\n  every online node, then enables and starts it. It's safe to run again.\n\n")
		if !confirm("  Install and mount on " + strings.Join(online, ", ") + "?") {
			logf("cancelled")
			return nil
		}
	}
	payload := nasPayload(check, cfg, apps)
	for _, n := range online {
		fmt.Fprintf(os.Stderr, "  %s:\n", n)
		if err := cl.run(n, "bash -s", cmdOpts{stdin: strings.NewReader(payload), stdout: os.Stderr}); err != nil {
			warnf("%s failed (see above): %v", n, err)
		}
	}
	for _, n := range offline {
		warnf("%s is offline. Re-run this when it's back", n)
	}
	return nil
}

// --- setup ----------------------------------------------------------------------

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

func askValue(label, help, current string, valid func(string) bool, optional bool) (string, error) {
	fmt.Fprintf(os.Stderr, "\n  %s\n%s", label, help)
	for {
		prompt := "  Value: "
		if current != "" {
			prompt = "  Value (press Enter to keep " + current + "): "
		} else if optional {
			prompt = "  Value (press Enter to skip): "
		}
		v, err := readLine(prompt)
		if err != nil {
			return "", err
		}
		if h, ok := hostFromURL(v); ok {
			fmt.Fprintf(os.Stderr, "  That's a web address. Only the host is needed here, so using: %s\n", h)
			v = h
		}
		if v == "" {
			v = current
		}
		if v == "" && optional {
			return "", nil
		}
		if v != "" && valid(v) {
			return v, nil
		}
		fmt.Fprintln(os.Stderr, "  That doesn't look like a valid value. Please try again.")
	}
}

// cmdSetup walks through the local settings file.
func (a *App) cmdSetup(args []string) error {
	if len(args) > 0 {
		return usageErr("setup")
	}
	if !isTerminal() {
		return fmt.Errorf("setup needs an interactive terminal")
	}
	p, err := configPath()
	if err != nil {
		return err
	}
	cur, err := loadConfig()
	if err != nil {
		return err
	}
	if cur == nil {
		cur = &Config{NFSOptions: defaultNFSOptions}
	}
	fmt.Fprintf(os.Stderr, `
  Let's go through your settings. They're stored only on this machine, in
    %s
  and are never part of the repo.
`, p)
	c := cur.clone()
	c.PVEHost, err = askValue("Proxmox entry node",
		"    This is the node nixlxc connects to, as root over SSH. Give its host name\n"+
			"    or address (a Host alias from ~/.ssh/config works too). The other nodes\n"+
			"    are reached through it, by their cluster node names.\n"+
			"    You don't need an SSH key: without one, ssh asks for the root password.\n",
		cur.PVEHost, validSSHTarget, false)
	if err != nil {
		return err
	}
	c.NASServer, err = askValue("NAS address (optional, only needed for apps that store data on the NAS)",
		"    Use the NAS's LAN address or local DNS name, without http:// or https://.\n"+
			"    It's used for NFS mounts only. Don't use its tailnet name: Headscale runs\n"+
			"    in this cluster, so storage would then depend on it being up.\n",
		cur.NASServer, validNASServer, true)
	if err != nil {
		return err
	}
	if c.NASServer != "" {
		c.NASExportBase, err = askValue("NAS export base path",
			"    This is the NFS path of the parent dataset, which holds one child dataset\n"+
				"    per app. For example /mnt/<pool>/data, so that an app is mounted from\n"+
				"    /mnt/<pool>/data/<app>. An app whose data lives elsewhere can get its\n"+
				"    own path in the next step.\n",
			cur.NASExportBase, validNASExport, false)
		if err != nil {
			return err
		}
		c.NFSOptions, err = askValue("NFS mount options",
			"    These apply to every NAS mount. The default is fine unless you know you\n"+
				"    need something else.\n",
			cur.NFSOptions, validNFSOptions, false)
		if err != nil {
			return err
		}
		if err := a.setupNASPaths(c); err != nil {
			return err
		}
	} else {
		c.NASExportBase = ""
	}
	fmt.Fprintf(os.Stderr, "\n  This is what will be saved:\n\n%s\n\n", indent(string(c.render()), "    "))
	if !confirm("  Save these settings?") {
		logf("nothing was saved")
		return nil
	}
	path, err := saveConfig(c)
	if err != nil {
		return err
	}
	logf("saved %s", path)
	a.cfg, a.cl = c, nil
	if confirm("  Test the SSH connection to the cluster now?") {
		cl, err := a.cluster()
		if err != nil {
			return err
		}
		nodes, err := cl.nodes()
		if err != nil {
			return err
		}
		var names []string
		for _, n := range nodes {
			names = append(names, n.Name)
		}
		logf("connected to %s; cluster nodes: %s", cl.entryNode, strings.Join(names, " "))
		for _, n := range nodes {
			if n.Online && n.Name != cl.entryNode {
				if err := cl.ensureMaster(n.Name); err != nil {
					warnf("%v", err)
				} else {
					logf("%s reachable through %s", n.Name, cl.entryNode)
				}
			}
		}
	}
	return nil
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
		warnf("%s in your settings is for an app no host uses (NAS apps: %s). It's ignored; remove it in Settings if it's stale", k, strings.Join(apps, " "))
	}
}

// setupNASPaths: every NAS app from the repo with its export path; the user
// picks apps to give a custom path, or to reset to <base>/<app>.
func (a *App) setupNASPaths(c *Config) error {
	apps, err := a.repo.NASApps()
	if err != nil || len(apps) == 0 {
		return err
	}
	fmt.Fprintf(os.Stderr, "\n  NAS export paths\n"+
		"    By default each app's data is the NFS export %s/<app>. If an app's\n"+
		"    data lives somewhere else on the NAS, give it its own path here.\n", c.NASExportBase)
	for {
		items := make([]item, len(apps))
		for i, app := range apps {
			p, custom := c.NASExport(app)
			kind := "default"
			if custom {
				kind = "custom"
			}
			items[i] = item{label: app, detail: fmt.Sprintf("%s  (%s)", p, kind)}
		}
		for _, k := range c.unusedNASPaths(apps) {
			items = append(items, item{label: k, detail: "not used by any host (ignored)", disabled: true})
		}
		i, err := pickOne("Change which app's path?", items, "App (Enter = done)")
		if err != nil {
			return err
		}
		if i < 0 {
			return nil
		}
		app := apps[i]
		if _, custom := c.NASExport(app); custom {
			j, err := pickOne(app+" has a custom path", []item{
				{label: "Change it", detail: "enter a different export path"},
				{label: "Reset to default", detail: c.NASExportBase + "/" + app},
			}, "Choose")
			if err != nil {
				return err
			}
			if j < 0 {
				continue
			}
			if j == 1 {
				c.setNASPath(app, "")
				continue
			}
		}
		cur := c.NASPaths[nasPathKey(app)]
		p, err := askValue("Export path for "+app,
			"    The NFS export holding "+app+"'s data, e.g. /mnt/<pool>/media/"+app+".\n"+
				"    The same share settings apply wherever it lives: Mapall, allowed\n"+
				"    hosts, and the .nas marker at its root (docs/deploy.md).\n",
			cur, validNASExport, true)
		if err != nil {
			return err
		}
		if p != "" {
			c.setNASPath(app, p)
		}
	}
}
