{
  description = "Minimal, locked-down NixOS LXC servers for Proxmox (one service per container)";

  inputs = {
    # Base system. Hosts auto-upgrade this input to the latest commit on the
    # stable branch (see modules/auto-upgrade.nix). Stable only, never unstable.
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.11";

    # The "primary" package of each server is taken from its own copy of
    # nixpkgs. Each one tracks the same stable branch but stays at the commit
    # recorded in flake.lock until you bump it on purpose:
    #   nix flake update nixpkgs-headscale
    # Auto-upgrade never touches these, so the main service only changes when
    # you choose to change it.
    nixpkgs-headscale.url = "github:NixOS/nixpkgs/nixos-26.11";
    nixpkgs-newt.url = "github:NixOS/nixpkgs/nixos-26.11";
    nixpkgs-immich.url = "github:NixOS/nixpkgs/nixos-26.11";
    nixpkgs-navidrome.url = "github:NixOS/nixpkgs/nixos-26.11";
  };

  outputs =
    { self, nixpkgs, ... }@inputs:
    let
      # Every host is an x86_64 Proxmox LXC for now.
      mkHost =
        name:
        {
          system ? "x86_64-linux",
        }:
        nixpkgs.lib.nixosSystem {
          inherit system;
          specialArgs = { inherit inputs; };
          modules = [
            ./modules
            ./site.nix
            ./hosts/${name}
            { networking.hostName = name; }
          ];
        };

      # One entry per container. The attribute name is the hostname passed to
      # scripts/deploy-lxc.sh and must match hosts/<name>/ and secrets/<name>/.
      hosts = {
        headscale = { };
        immich = { };
        music = { };
        # Base image every container is created from (no service).
        lxc-template = { };
      };
    in
    {
      nixosConfigurations = builtins.mapAttrs mkHost hosts;

      # Proxmox LXC template tarball. modules/lxc.nix already imports proxmox-lxc.nix,
      # so the system's own image is used (system.build.images.proxmox-lxc would
      # import it a second time and warn). Same derivation either way.
      #   nix build .#lxc-template
      #   -> result/tarball/nixos-image-lxc-proxmox-*.tar.xz
      packages.x86_64-linux.lxc-template =
        self.nixosConfigurations.lxc-template.config.system.build.image;

      # `nix flake check` builds every host's system closure (eval + build).
      checks.x86_64-linux = builtins.mapAttrs (
        _: cfg: cfg.config.system.build.toplevel
      ) self.nixosConfigurations;

      formatter.x86_64-linux = nixpkgs.legacyPackages.x86_64-linux.nixfmt;
    };
}
