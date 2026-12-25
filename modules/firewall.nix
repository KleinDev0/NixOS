# Default-deny inbound. Only SSH is open (see ssh.nix).
# Service ports are opened per host, on the tailscale0 interface only:
#   networking.firewall.interfaces.tailscale0.allowedTCPPorts = [ ... ];
{
  networking.firewall = {
    enable = true;
    allowPing = false;
    allowedTCPPorts = [ ];
    allowedUDPPorts = [ ];
    logRefusedConnections = true;
  };
}
