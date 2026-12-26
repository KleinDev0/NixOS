# nixos-configs

Minimal, locked-down NixOS servers that run as **Proxmox LXC containers**.
Each container runs one service, and everything lives in this flake.

| Host        | Service                       | Pinned (manual update)  | Reachable via                |
|-------------|-------------------------------|-------------------------|------------------------------|
| `authentik` | Authentik + Pangolin Newt     | authentik, fosrl-newt   | Public, through Pangolin only |
| `ca`        | step-ca (internal CA)         | none                    | Its own network only         |
| `gitea`     | Gitea (this repo's Git server) | gitea                  | Tailnet as `git`, HTTPS, ports 3000 and 2222 |
| `headscale` | Headscale + Pangolin Newt     | headscale, fosrl-newt   | Public, through Pangolin only |
| `immich`    | Immich (+ machine learning)   | immich                  | Tailnet, port 2283 and HTTPS |
| `music`     | Navidrome                     | navidrome               | Tailnet, port 4533 and HTTPS |

## Principles

- **Minimal**: uses the upstream `profiles/minimal.nix`. No default packages, docs or fonts.
  Nothing extra is installed unless a host asks for it.
- **Locked down**: inbound is default-deny. Only TCP 22 (OpenSSH) is open.
  Service ports are opened on `tailscale0` only. No ping.
  On the tailnet, anything the access policy (`hosts/headscale/policy.nix`) does not allow is blocked.
  SSH accepts keys only, for the admin user only. No root login, no passwords.
- **Tailscale everywhere**: every host joins the Headscale tailnet with Tailscale SSH, unless its `container.conf` says `TAILNET=no` (headscale and authentik do).
  Tailscale SSH stays off: the access policy has no rule for it (see docs/deploy.md).
  OpenSSH works on the local network.
- **Auto-updates, except the primary service**: hosts rebuild nightly with the base
  `nixpkgs` moved to the latest stable commit. Each service's main package comes
  from its own `nixpkgs-<service>` input, which stays at the commit in `flake.lock`.
  Hosts follow the `main` branch, so anything merged there reaches every host by the next
  nightly run. `repo.json` says where they get it: GitHub, or our own Gitea (`nixlxc git` moves it).
- **Reproducible**: flakes with every input locked. **Stable branch only** (`nixos-26.11`).

## Layout

```
flake.nix            inputs (base + pinned per service) and host list
site.nix             site-wide settings: admin user name, time zone
repo.json            where hosts get this repo from: GitHub or Gitea
modules/             baseline every host imports
  lxc.nix            Proxmox LXC support
  base.nix           minimal profile, users, sudo, nix settings, pinned package sets
  ssh.nix            hardened OpenSSH; installs the admin key from Proton Pass at deploy
  firewall.nix       default-deny
  secrets.nix        /var/lib/secrets convention (paths only, never values)
  nas.nix            NAS bind-mount guard (apps refuse to start without the .nas marker)
  tailscale.nix      Tailscale client + Tailscale SSH (joining is done by nixlxc)
  host-conf.nix      tailnet name and port 80 from hosts/<name>/container.conf
  auto-upgrade.nix   nightly upgrade (base nixpkgs only), and how a host gets this repo
  internal-tls.nix   HTTPS with certificates from our own CA (hosts/ca)
certs/               the CA's public certificates, and settings.json (domain, addresses)
hosts/<name>/        one directory per server/service
  default.nix        NixOS config (nixosConfigurations.<name>)
  container.conf     Proxmox sizing/network for nixlxc deploy (non-secret)
  policy.nix         headscale only: who may reach what on the tailnet (policy-check.nix tests it)
hosts/lxc-template/  base image every container starts from
secrets/<name>/      <service>.env.tmpl: pass:// references (+ help) for pass-cli inject
cli/                 nixlxc: deploy dashboard and commands (Go), run from the dev box
docs/deploy.md       deployment guide
SECRETS.md           secret inventory
```

## Before first deploy

Nothing identifying is in this public repo: your SSH public key, the domains
(Headscale URL, MagicDNS domain, Pangolin endpoint) and your Proxmox/NAS addresses live in
Proton Pass or in a local settings file on your dev box (the Settings tab), and are
applied at deploy time (see SECRETS.md).
The repo builds as-is (`nix flake check`).

## Deploying

From your dev box (any Linux machine with Nix), nothing installed on Proxmox:

```sh
git clone https://github.com/KleinDev0/NixOS.git nixos-configs && cd nixos-configs
nix develop    # nixlxc, pass-cli, ssh, git
nixlxc         # dashboard: hosts, secrets, NAS mounts and settings, with every change shown as a plan first
```

`nixlxc` drives Proxmox over root SSH (one entry node; the others through it); the
cluster view can optionally be read through the Proxmox API with a read-only token.
The Hosts tab shows which hosts are deployed and where. Containers can be
migrated between nodes with Proxmox's own tools.
Full guide, including one-time setup and rotation: **[docs/deploy.md](docs/deploy.md)**.

```sh
nix build .#lxc-template   # base template tarball -> result/tarball/*.tar.xz
```

## Secrets

No secret values live in this repo, in any form. Services read
`/var/lib/secrets/<service>.env` at runtime. That file is rendered from Proton Pass
(`secrets/<host>/<service>.env.tmpl`, `pass://` references only) and pushed in by the
deploy tool. Inventory and rules: **[SECRETS.md](SECRETS.md)**.

## Day to day

```sh
nix flake check                                   # eval + build all hosts
nixos-rebuild switch --flake .#immich \
  --target-host admin@immich --sudo                # push a change to a running host over SSH

nix flake update nixpkgs                          # bump base for everything
nix flake update nixpkgs-immich                   # deliberately upgrade Immich
```
