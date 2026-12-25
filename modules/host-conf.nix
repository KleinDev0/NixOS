# The settings of hosts/<name>/container.conf that the container itself needs.
# nixlxc edits that file (Hosts tab, e) and reads the rest of it.
#
#   TAILNET_NAME  the machine's name on the tailnet (default: the host name)
#   WEB_PORT      the port that port 80 on the tailnet leads to (default: none)
#
# /etc/nixlxc/host.json records what this system was built with, so nixlxc can
# tell which ports are open where and whether a change still has to be deployed.
{ config, lib, ... }:
let
  hostName = config.networking.hostName;
  file = ../hosts + "/${hostName}/container.conf";
  lines = lib.optionals (builtins.pathExists file) (lib.splitString "\n" (builtins.readFile file));
  # The last line for a key wins, as in nixlxc.
  get =
    key: default:
    let
      values = builtins.filter (v: v != null) (map (builtins.match "${key}=(.*)") lines);
      value = if values == [ ] then "" else builtins.head (lib.last values);
    in
    if value == "" then default else value;

  tailnetName = get "TAILNET_NAME" hostName;
  webPort = get "WEB_PORT" null;
  fw = config.networking.firewall;
  ports = f: {
    tcp = f.allowedTCPPorts;
    udp = f.allowedUDPPorts;
    tcpRanges = f.allowedTCPPortRanges;
    udpRanges = f.allowedUDPPortRanges;
  };
in
{
  # Reported on every start, so the name follows this file without joining again.
  services.tailscale.extraSetFlags = [ "--hostname=${tailnetName}" ];

  # Port 80 on the tailnet leads to the service's own port. Only traffic from
  # the tailnet is redirected; nothing listens on 80. A container without NAT
  # support keeps its firewall and only loses the redirect.
  networking.firewall.extraCommands = ''
    ip46tables -w -t nat -N nixlxc-web 2>/dev/null || true
    ip46tables -w -t nat -F nixlxc-web 2>/dev/null || true
  ''
  + lib.optionalString (webPort != null) ''
    ip46tables -w -t nat -C PREROUTING -j nixlxc-web 2>/dev/null \
      || ip46tables -w -t nat -A PREROUTING -j nixlxc-web || true
    ip46tables -w -t nat -A nixlxc-web -i tailscale0 -p tcp --dport 80 -j REDIRECT --to-ports ${webPort} \
      || echo "port 80 could not be redirected to ${webPort}" >&2
  '';
  networking.firewall.interfaces.tailscale0.allowedTCPPorts = lib.optional (webPort != null) (
    lib.toInt webPort
  );

  environment.etc."nixlxc/host.json".text = builtins.toJSON {
    inherit tailnetName;
    webPort = if webPort == null then "" else webPort;
    everywhere = ports fw;
  };
}
