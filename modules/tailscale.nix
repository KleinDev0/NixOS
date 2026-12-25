# Tailscale on every host, joined to our Headscale tailnet, with Tailscale SSH.
#
# First join (until secrets management is set up), on the host:
#   sudo tailscale up --login-server <site.headscaleUrl> --ssh
# Or drop a pre-auth key at the path below (root-only, mode 0400) and restart
# tailscaled-autoconnect. The key is read at runtime, so it never enters the
# Nix store.
{ config, ... }:
{
  services.tailscale = {
    enable = true;
    # No inbound port opened. Tailscale gets through NAT using outbound connections.
    openFirewall = false;
    authKeyFile = "/var/lib/secrets/tailscale-authkey";
    extraUpFlags = [
      "--login-server=${config.site.headscaleUrl}"
      "--ssh"
    ];
    # Applied on every start, even if the node was joined manually.
    extraSetFlags = [ "--ssh" ];
  };

  # Don't fail the boot or switch if the key file hasn't been provisioned yet.
  systemd.services.tailscaled-autoconnect.unitConfig.ConditionPathExists =
    config.services.tailscale.authKeyFile;
}
