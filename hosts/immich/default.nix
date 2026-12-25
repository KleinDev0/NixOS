# Immich photo server. Reachable over the tailnet only.
#
# Pinned (manual updates only): immich (server + machine learning).
# PostgreSQL and Redis follow the auto-updated base, and the PostgreSQL major
# version is fixed by system.stateVersion.
{ config, ... }:
{
  services.immich = {
    enable = true;
    package = config.site.pinnedPkgs.immich.immich;
    host = "0.0.0.0"; # The firewall limits access to tailscale0.
    port = 2283;
    # Put photos on a Proxmox bind mount (mpX) here, not on the rootfs.
    mediaLocation = "/var/lib/immich";
    machine-learning.enable = true;
  };

  networking.firewall.interfaces.tailscale0.allowedTCPPorts = [ config.services.immich.port ];
}
