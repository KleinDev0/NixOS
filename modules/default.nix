# Baseline imported by every host: minimal, locked down, Tailscale-connected.
{
  imports = [
    ./site-options.nix
    ./lxc.nix
    ./base.nix
    ./secrets.nix
    ./nas.nix
    ./ssh.nix
    ./firewall.nix
    ./tailscale.nix
    ./auto-upgrade.nix
  ];
}
