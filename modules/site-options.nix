# Typed options for the values set in ../site.nix.
{ lib, ... }:
let
  inherit (lib) mkOption types;
in
{
  options.site = {
    adminUser = mkOption {
      type = types.str;
      description = "Name of the admin login user (SSH, sudo).";
    };

    adminSshKeys = mkOption {
      type = types.listOf types.str;
      description = "Public SSH keys authorised for the admin user.";
    };

    headscaleUrl = mkOption {
      type = types.str;
      description = "Public URL of the Headscale control server.";
    };

    flakeUrl = mkOption {
      type = types.nullOr types.str;
      description = "Flake URI that hosts auto-upgrade from (null disables auto-upgrade).";
    };

    timeZone = mkOption {
      type = types.str;
      default = "UTC";
    };

    pinnedPkgs = mkOption {
      type = types.raw;
      readOnly = true;
      internal = true;
      description = "Package sets from the pinned nixpkgs inputs, keyed by input suffix.";
    };
  };
}
