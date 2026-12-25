# Proxmox LXC container support.
#
# Containers are created with `pct create --ostype unmanaged`, so Proxmox does
# NOT write any network config inside the container. eth0 is configured here
# instead: DHCP by default. For a fixed address, give the container a
# DHCP reservation (set HWADDR in hosts/<name>/container.conf), or override
# systemd.network.networks."20-eth0" in that host's config.
# NixOS sets the hostname so it matches the Tailscale/MagicDNS name.
{ lib, modulesPath, ... }:
{
  imports = [ (modulesPath + "/virtualisation/proxmox-lxc.nix") ];

  proxmoxLXC = {
    privileged = false;
    manageNetwork = false;
    manageHostName = true;
  };

  systemd.network.networks."20-eth0" = lib.mkDefault {
    matchConfig.Name = "eth0";
    networkConfig = {
      DHCP = "yes";
      IPv6AcceptRA = true;
    };
    linkConfig.RequiredForOnline = "routable";
  };
}
