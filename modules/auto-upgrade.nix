# Unattended upgrades.
#
# Each night the host rebuilds from site.flakeUrl. The base `nixpkgs` input is
# moved to the newest commit on the stable branch. The pinned
# `nixpkgs-<service>` inputs stay at the commits in flake.lock, so each
# server's primary package only changes when you bump it in the repo and push.
{ config, lib, ... }:
let
  inherit (config.site) flakeUrl;
in
{
  warnings = lib.optional (flakeUrl == null) ''
    site.flakeUrl is not set, so auto-upgrade is DISABLED on ${config.networking.hostName}.
  '';

  system.autoUpgrade = lib.mkIf (flakeUrl != null) {
    enable = true;
    flake = "${flakeUrl}#${config.networking.hostName}";
    flags = [
      "--override-input"
      "nixpkgs"
      "github:NixOS/nixpkgs/nixos-26.11"
      "-L"
    ];
    dates = "03:30";
    randomizedDelaySec = "45min";
    persistent = true;
    # A container reboot is quick, and kernel updates come from the Proxmox host anyway.
    allowReboot = false;
  };
}
