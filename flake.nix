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
    nixpkgs-authentik.url = "github:NixOS/nixpkgs/nixos-26.11";
    nixpkgs-gitea.url = "github:NixOS/nixpkgs/nixos-26.11";
    nixpkgs-headscale.url = "github:NixOS/nixpkgs/nixos-26.11";
    nixpkgs-newt.url = "github:NixOS/nixpkgs/nixos-26.11";
    nixpkgs-immich.url = "github:NixOS/nixpkgs/nixos-26.11";
    nixpkgs-navidrome.url = "github:NixOS/nixpkgs/nixos-26.11";
  };

  outputs =
    { self, nixpkgs, ... }@inputs:
    let
      # The dev box tooling (nixlxc and what it runs) comes from the same
      # stable nixpkgs as the hosts.
      pkgs = nixpkgs.legacyPackages.x86_64-linux;
      inherit (nixpkgs) lib;

      # nixlxc: the deploy dashboard and its commands (cli/). Its tests also parse every
      # hosts/*/container.conf and secrets/**/*.env.tmpl, so `nix flake check`
      # catches a broken one.
      nixlxc = pkgs.buildGoModule {
        pname = "nixlxc";
        version = "0.1.0";
        src = lib.fileset.toSource {
          root = ./.;
          fileset = lib.fileset.unions [
            ./cli
            ./secrets
            ./certs
            ./repo.json
            (lib.fileset.fileFilter (f: f.name == "container.conf") ./hosts)
          ];
        };
        modRoot = "cli";
        # "." is the program; "tui" is listed so its tests run in the check too.
        subPackages = [
          "."
          "tui"
        ];
        vendorHash = "sha256-7wsTtlJJTh3M4YjRn6wq0TxFZIP/XdazIGPemPJhlrY=";
        env.CGO_ENABLED = 0;
        ldflags = [
          "-s"
          "-w"
        ];
        postInstall = ''
          mv $out/bin/cli $out/bin/nixlxc
        '';
        meta = {
          description = "Dashboard and deploys for this repo's NixOS LXC containers on Proxmox";
          mainProgram = "nixlxc";
        };
      };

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
      # `nixlxc deploy` and must match hosts/<name>/ and secrets/<name>/.
      hosts = {
        authentik = { };
        ca = { };
        gitea = { };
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
      packages.x86_64-linux = {
        lxc-template = self.nixosConfigurations.lxc-template.config.system.build.image;
        inherit nixlxc;
      };

      #   nix run .#nixlxc -- status
      apps.x86_64-linux = rec {
        nixlxc = {
          type = "app";
          program = lib.getExe self.packages.x86_64-linux.nixlxc;
          meta.description = "Dashboard and deploys for this repo's NixOS LXC containers on Proxmox";
        };
        default = nixlxc;
      };

      # `nix develop` at the repo root: everything nixlxc needs, on the dev box
      # only (nothing is installed into the system, nothing on Proxmox).
      devShells.x86_64-linux.default = pkgs.mkShell {
        packages = [
          self.packages.x86_64-linux.nixlxc
          pkgs.proton-pass-cli # pass-cli
          pkgs.openssh
          pkgs.git
          # for working on cli/
          pkgs.go
          pkgs.gopls
          pkgs.gotools
        ];
        shellHook = ''
          echo "nixlxc is ready: run 'nixlxc' for the dashboard, 'nixlxc help' for commands."
        '';
      };

      # `nix flake check` builds every host's system closure (eval + build)
      # and nixlxc (which runs its go tests).
      checks.x86_64-linux =
        builtins.mapAttrs (_: cfg: cfg.config.system.build.toplevel) self.nixosConfigurations
        // {
          inherit nixlxc;
          headscale-policy = pkgs.callPackage ./hosts/headscale/policy-check.nix {
            inherit (self.nixosConfigurations.headscale) config;
          };
        };

      formatter.x86_64-linux = nixpkgs.legacyPackages.x86_64-linux.nixfmt;
    };
}
