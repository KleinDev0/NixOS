# Navidrome (music streaming). Reachable over the tailnet only.
#
# Pinned (manual updates only): navidrome.
{ config, ... }:
{
  services.navidrome = {
    enable = true;
    package = config.site.pinnedPkgs.navidrome.navidrome;
    settings = {
      Address = "0.0.0.0"; # The firewall limits access to tailscale0.
      Port = 4533;
      # Read-only Proxmox bind mount of the music library.
      MusicFolder = "/srv/music";
      EnableInsightsCollector = false;
    };
    # ND_PASSWORDENCRYPTIONKEY, rendered from secrets/music/navidrome.env.tmpl.
    # Without it, Navidrome encrypts stored passwords with its built-in default key.
    environmentFile = "${config.site.secretsDir}/navidrome.env";
  };

  networking.firewall.interfaces.tailscale0.allowedTCPPorts = [
    config.services.navidrome.settings.Port
  ];
}
