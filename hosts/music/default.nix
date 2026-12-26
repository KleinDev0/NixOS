# Navidrome (music streaming). Reachable over the tailnet only.
#
# Pinned (manual updates only): navidrome.
#
# NAS: dataset data/navidrome (the music library) -> /mnt/nas/navidrome ->
# /srv/music, READ-ONLY. Navidrome's own database and cache stay on the
# container's disk. On the NAS: the library readable by 102002 (uid 2002 +
# 100000; world-readable is fine), NFS share Mapall 102002/102002, Read Only.
{ config, ... }:
{
  services.navidrome = {
    enable = true;
    package = config.site.pinnedPkgs.navidrome.navidrome;
    settings = {
      Address = "0.0.0.0"; # The firewall limits access to tailscale0.
      Port = 4533;
      MusicFolder = "/srv/music"; # the NAS bind mount (container.conf MP0, ro)
      EnableInsightsCollector = false;
    };
    # ND_PASSWORDENCRYPTIONKEY, rendered from secrets/music/navidrome.env.tmpl.
    # Without it, Navidrome encrypts stored passwords with its built-in default key.
    environmentFile = "${config.site.secretsDir}/navidrome.env";
  };

  # Fixed IDs so access on the NAS never changes (see modules/nas.nix).
  users.users.navidrome.uid = 2002;
  users.groups.navidrome.gid = 2002;

  site.nas.navidrome = {
    path = config.services.navidrome.settings.MusicFolder;
    units = [ "navidrome" ];
  };

  # HTTPS next to the HTTP port (modules/internal-tls.nix).
  site.https.port = config.services.navidrome.settings.Port;

  networking.firewall.interfaces.tailscale0.allowedTCPPorts = [
    config.services.navidrome.settings.Port
  ];
}
