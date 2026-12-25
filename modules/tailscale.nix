# Tailscale on every host, joined to our Headscale tailnet, with Tailscale SSH.
#
# Nothing about the tailnet lives in Nix (no Headscale URL, no key), so no
# identifying detail reaches this public repo or the Nix store. Joining is done
# by `nixlxc deploy` (after the rebuild) and `nixlxc join`:
#   1. mint a single-use, short-lived, tagged pre-auth key on the Headscale
#      container, and read the Headscale URL from that container's runtime config
#   2. push the key to /var/lib/secrets/tailscale-authkey (root, 0600)
#   3. tailscale up --login-server=<url> --auth-key=file:<that file> --ssh
#   4. delete the key file, whether or not the join worked
# The node keeps its identity and control server in /var/lib/tailscale, so it
# never needs a key or the URL again unless it's removed from Headscale.
# Boots and rebuilds never depend on a key.
{
  services.tailscale = {
    enable = true;
    # No inbound port opened. Tailscale gets through NAT using outbound connections.
    openFirewall = false;
    # Applied on every start, so Tailscale SSH stays on even after a manual join.
    extraSetFlags = [ "--ssh" ];
  };

  # And on every switch. By default only a starting tailscaled runs this unit,
  # so a changed flag (such as --hostname, modules/host-conf.nix) would wait
  # for the next restart.
  systemd.services.tailscaled-set.wantedBy = [ "multi-user.target" ];
}
