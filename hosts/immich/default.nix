# Immich photo server. Reachable over the tailnet only.
#
# Pinned (manual updates only): immich (server + machine learning).
# PostgreSQL and Redis follow the auto-updated base, and the PostgreSQL major
# version is fixed by system.stateVersion. The database stays on the
# container's own disk; only media lives on the NAS.
#
# NAS: dataset data/immich -> /mnt/nas/immich -> /var/lib/immich (read-write).
# On the NAS: owned by 102001:102001 (uid 2001 + 100000), mode 0700, and the NFS
# share set to Mapall 102001/102001 (docs/deploy.md explains why it's required).
{ config, ... }:
{
  services.immich = {
    enable = true;
    package = config.site.pinnedPkgs.immich.immich;
    host = "0.0.0.0"; # The firewall limits access to tailscale0.
    port = 2283;
    mediaLocation = "/var/lib/immich"; # the NAS bind mount (container.conf MP0)
    machine-learning.enable = true;
  };

  # Fixed IDs so the owner on the NAS never changes (see modules/nas.nix).
  users.users.immich.uid = 2001;
  users.groups.immich.gid = 2001;

  site.nas.immich = {
    path = config.services.immich.mediaLocation;
    units = [ "immich-server" ];
  };

  # HTTPS next to the HTTP port (modules/internal-tls.nix).
  site.https.port = config.services.immich.port;

  networking.firewall.interfaces.tailscale0.allowedTCPPorts = [ config.services.immich.port ];
}
