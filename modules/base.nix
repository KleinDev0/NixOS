# Minimal base system: no default packages, no docs, flakes only.
{
  config,
  lib,
  inputs,
  pkgs,
  modulesPath,
  ...
}:
let
  cfg = config.site;
  system = pkgs.stdenv.hostPlatform.system;
in
{
  imports = [ (modulesPath + "/profiles/minimal.nix") ];

  # Package sets for the pinned "primary" packages (see flake.nix).
  site.pinnedPkgs = {
    headscale = inputs.nixpkgs-headscale.legacyPackages.${system};
    newt = inputs.nixpkgs-newt.legacyPackages.${system};
    immich = inputs.nixpkgs-immich.legacyPackages.${system};
    navidrome = inputs.nixpkgs-navidrome.legacyPackages.${system};
  };

  # --- Minimal footprint ---------------------------------------------------
  # The upstream minimal profile (imported below) turns off docs, default
  # packages (perl, rsync, strace), command-not-found and xdg icons/sounds/mime.
  fonts.fontconfig.enable = false;
  # Security-focused tools can be added per host, but none are installed by default.
  environment.systemPackages = [ ];
  # Flakes are fetched and rebuilt inside the container, which needs git.
  programs.git.enable = true;

  time.timeZone = cfg.timeZone;

  # --- Users ----------------------------------------------------------------
  # Users are fully declarative: anything not defined here is removed.
  users.mutableUsers = false;
  users.users.${cfg.adminUser} = {
    isNormalUser = true;
    extraGroups = [ "wheel" ];
    openssh.authorizedKeys.keys = cfg.adminSshKeys;
    # No password: the only way in is an SSH key (or `pct enter` on the host).
    hashedPassword = "!";
  };
  users.users.root.hashedPassword = "!";

  assertions = [
    {
      assertion = cfg.adminSshKeys != [ ];
      message = "site.adminSshKeys is empty. Add at least one public key in site.nix or nobody can log in.";
    }
  ];

  # Key-only logins have no password to type, so wheel uses sudo without one.
  # Only wheel members can run the sudo binary at all.
  security.sudo.execWheelOnly = true;
  security.sudo.wheelNeedsPassword = false;

  # --- Nix ------------------------------------------------------------------
  nix = {
    channel.enable = false;
    settings = {
      experimental-features = [
        "nix-command"
        "flakes"
      ];
      allowed-users = [ "@wheel" ];
      # Needed so `nixos-rebuild --target-host` can copy closures in.
      trusted-users = [ "@wheel" ];
      auto-optimise-store = true;
    };
    gc = {
      automatic = true;
      dates = "weekly";
      options = "--delete-older-than 14d";
    };
  };

  # --- Logging --------------------------------------------------------------
  services.journald.settings.Journal.SystemMaxUse = "500M";

  # Don't change this after the first deploy. It sets defaults for stateful
  # data (e.g. the PostgreSQL major version) and isn't the release you run.
  system.stateVersion = lib.mkDefault "26.11";
}
