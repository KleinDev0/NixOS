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
