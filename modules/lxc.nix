# Proxmox LXC container support.
# Proxmox handles the network (DHCP/static) through the container config;
# NixOS sets the hostname so it matches the Tailscale/MagicDNS name.
{ modulesPath, ... }:
{
  imports = [ (modulesPath + "/virtualisation/proxmox-lxc.nix") ];

  proxmoxLXC = {
    privileged = false;
    manageNetwork = false;
    manageHostName = true;
  };
}
