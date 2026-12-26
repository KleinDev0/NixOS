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
    authentik = inputs.nixpkgs-authentik.legacyPackages.${system};
    gitea = inputs.nixpkgs-gitea.legacyPackages.${system};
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
    # No password. The SSH key is NOT in Nix (the repo is public): it comes from
    # Proton Pass at deploy time and is installed by the admin-ssh unit
    # (modules/ssh.nix). `pct enter` on the Proxmox node always works too.
    hashedPassword = "!";
  };
  users.users.root.hashedPassword = "!";
  # NixOS refuses to build when no wheel user has a password or key *in Nix*.
  # The key is provisioned at runtime instead, and every deploy pushes it
  # (secrets/common/admin-ssh.env.tmpl), so this check doesn't apply.
  users.allowNoPasswordLogin = true;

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
