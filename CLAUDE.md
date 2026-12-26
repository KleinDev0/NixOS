# nixos-configs

NixOS servers as Proxmox LXC containers, one service each, plus `nixlxc` (Go, `cli/`), the
dashboard that deploys them. Start with README.md. Details: docs/deploy.md (how everything is
operated) and SECRETS.md (where secrets live).

## Rules

- **Pushing to `main` is deploying.** Every host rebuilds itself from `main` each night (03:30 UTC, up
  to 45 minutes later), on GitHub or on our Gitea: `repo.json` says which. Never push, or merge to `main`, without the user's yes.
- **The repo is public**, until the user has closed it on GitHub. Its history stays public. No secrets, domains, email addresses, LAN addresses or Proxmox node
  names in code, tests, docs or commits. Exceptions: the test domain `c2`, the invented
  certificate network `10.50.0.0/24`, and the admin's user name `klein`.
- **nixlxc makes the changes, not Claude.** Build the ability into nixlxc; the user runs it. Don't
  contact Proxmox, Proton Pass or a running host unless the user asks for that.
- In nixlxc, reading never changes anything, and every change is a `state.Plan` that the user
  accepts first (see the top of `cli/state/state.go`).
- The user may have nixlxc open. Never touch `/run/user/*/nixlxc.*` or `/dev/shm/nixlxc.*`. An open
  copy reads `secrets/` and `hosts/` live, so new template syntax breaks it until it is restarted.
- Text for the user (UI, docs) is plain, short, full sentences.

## Checks

Run all of these before calling something done. The second one simulates Proxmox and Proton Pass
and is easy to forget; it has caught real bugs.

```sh
CGO_ENABLED=0 nix shell --inputs-from . nixpkgs#go nixpkgs#git nixpkgs#openssh -c sh -c \
  'cd cli && gofmt -l . ; go vet ./... && go test ./... && NIXLXC_E2E=1 go test -count=1 ./...'
nix flake check
```

- `git add` new files first: Nix doesn't see untracked ones.
- A new Go dependency needs a new `vendorHash` in flake.nix. Set a fake hash to get the right one.
- To prove a change doesn't affect a host, compare
  `nix eval --raw .#nixosConfigurations.<host>.config.system.build.toplevel.drvPath` before and after.

## Decisions, and why

- **Own CA (`hosts/ca`, step-ca) instead of Let's Encrypt**: the names are made up, so no public CA
  can sign them. `certs/settings.json` holds the domain and addresses for both Nix and nixlxc.
- **The root is limited to its domain** by a name constraint, so a stolen key is useless elsewhere.
  Changing the domain therefore means a new root on every device. `c2` is only for testing.
- **The root key is only in Proton Pass, in its own vault** (`NixlxcRootCA`): access tokens reach one
  vault, so everyday ones can't read it. It must never be in a template or on a server.
- **`ca` is offline**: only on the certificate network (a Proxmox SDN network without a gateway), no
  tailnet, no SSH. nixlxc builds it on the dev box and copies it in (`OFFLINE=yes`). It gets updates
  only when the user updates it.
- **Our own Gitea (`hosts/gitea`) instead of GitHub**: what the lab looks like is nobody's business,
  and a leaked secret stays inside. `nixlxc git` moves the repo; the user runs it.
- **Hosts reach Gitea by its tailnet name first, then by its certificate network address**, always
  with our own CA checked for that name. Every host needs an address in `certs/settings.json`.
  The other services accept only the CA there, so a public host such as `headscale` gains nothing.
- **Anyone inside can read the repo on Gitea without a login**, so that no host needs a credential.
- **HTTP stays next to HTTPS**, for devices that don't accept the root. So no redirect to HTTPS and
  no HSTS, and port 80 keeps leading to the app (`WEB_PORT`).
- **Certificates last 90 days**, not less: there is no alerting and no remote access to Proxmox yet.
- **One Proton Pass login per run of nixlxc**, always logged out at the end. No saved login.
- **The Proxmox Console uses `--cmode shell`**: `console` shows a blank screen. That shell needs
  `exec /run/current-system/sw/bin/bash -l` before commands are found.
- **NixOS modules only, no Home Manager**: these are system services.

## Traps

- A host that can't reach Gitea keeps building from its last copy, without failing. `nixlxc git` names it.
- Tailscale lets tailnet traffic in ahead of a container's firewall. Only a Headscale policy limits it.
- `tailscale up --ssh` answers port 22 on the tailnet itself and, without an `ssh` policy section,
  refuses everyone. OpenSSH then only works over the LAN.
- Saving a Proton Pass item keeps only the fields the current checkout's template knows. Fields
  added on another branch are deleted.
- OpenSSH blocks an address after a few refused logins in a row. Reads must not each try to log in.
- GitHub limits anonymous API calls per address. Many Nix builds in an hour can hit it.
