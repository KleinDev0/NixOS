# nixos-configs

Minimal, locked-down NixOS servers that run as **Proxmox LXC containers**.
Each container runs one service, and everything lives in this flake.

| Host        | Service                       | Pinned (manual update)  | Reachable via                |
|-------------|-------------------------------|-------------------------|------------------------------|
| `headscale` | Headscale + Pangolin Newt     | headscale, fosrl-newt   | Public, through Pangolin only |
| `immich`    | Immich (+ machine learning)   | immich                  | Tailnet, port 2283           |
| `music`     | Navidrome                     | navidrome               | Tailnet, port 4533           |

## Principles

- **Minimal**: uses the upstream `profiles/minimal.nix`. No default packages, docs or fonts.
  Nothing extra is installed unless a host asks for it.
- **Locked down**: inbound is default-deny. Only TCP 22 (OpenSSH) is open.
  Service ports are opened on `tailscale0` only. No ping.
  SSH accepts keys only, for the admin user only. No root login, no passwords.
- **Tailscale everywhere**: every host joins the Headscale tailnet with Tailscale SSH.
  OpenSSH stays available as the fallback.
- **Auto-updates, except the primary service**: hosts rebuild nightly with the base
  `nixpkgs` moved to the latest stable commit. Each service's main package comes
  from its own `nixpkgs-<service>` input, which stays at the commit in `flake.lock`.
- **Reproducible**: flakes with every input locked. **Stable branch only** (`nixos-26.11`).

## Layout

```
flake.nix            inputs (base + pinned per service) and host list
site.nix             site-wide settings: admin user, SSH keys, Headscale URL, flake URL
modules/             baseline every host imports
  lxc.nix            Proxmox LXC support
  base.nix           minimal profile, users, sudo, nix settings, pinned package sets
  ssh.nix            hardened OpenSSH
  firewall.nix       default-deny
  tailscale.nix      Tailscale + Headscale login + Tailscale SSH
  auto-upgrade.nix   nightly upgrade (base nixpkgs only)
hosts/<name>/        one directory per server/service
```

## Before first deploy

1. Fill in the `TODO`s in `site.nix` (SSH keys are required: the build fails without them),
   and `hosts/headscale/default.nix` (domains, Pangolin endpoint).
2. Push this repo somewhere the servers can read it and set `site.flakeUrl`.
   Until then, auto-upgrade is off and the build warns about it.

## Building a container template

```sh
nix build .#nixosConfigurations.immich.config.system.build.tarball
# -> result/tarball/*.tar.xz ; copy it to Proxmox's vztmpl storage, then:
pct create <id> local:vztmpl/<file>.tar.xz \
  --ostype unmanaged --unprivileged 1 --features nesting=1 \
  --hostname immich --net0 name=eth0,bridge=vmbr0,ip=dhcp \
  --rootfs local-lvm:16 --cmode console
```

Tailscale needs `/dev/net/tun`. Add it to `/etc/pve/lxc/<id>.conf`:

```
dev0: /dev/net/tun
```

Data (Immich photos, music library) should live on Proxmox bind mounts (`mpX`),
not on the container rootfs.

## Secrets (until secrets management is set up)

These are read at runtime and never enter the Nix store. Create them by hand, owned by root, mode `0400`:

| Path                                  | Host        | Contents                                  |
|---------------------------------------|-------------|-------------------------------------------|
| `/var/lib/secrets/tailscale-authkey`  | all         | Headscale pre-auth key (optional)         |
| `/var/lib/secrets/newt.env`           | `headscale` | `NEWT_ID=...` and `NEWT_SECRET=...`       |

Without an auth key, join by hand: `sudo tailscale up --login-server <url> --ssh`.

## Day to day

```sh
# Flakes need: --extra-experimental-features 'nix-command flakes' on this dev box
nix flake check                                   # eval + build all hosts
nixos-rebuild switch --flake .#immich \
  --target-host admin@immich --sudo                # deploy over SSH (MagicDNS name)

nix flake update nixpkgs                          # bump base for everything
nix flake update nixpkgs-immich                   # deliberately upgrade Immich
```
