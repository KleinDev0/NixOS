# Secrets inventory

**This repo contains no secret values, plaintext or encrypted.** It holds only:

- the paths where secrets exist at runtime (`/var/lib/secrets/<service>.env`, root, 0600), and
- `pass://` references to where each value lives in Proton Pass.

`scripts/deploy-lxc.sh` and `scripts/rotate-secrets.sh` render
`secrets/<hostname>/<service>.env.tmpl` with `pass-cli inject` and push the result
into the container. See [docs/deploy.md](docs/deploy.md).

## Proton Pass items to create

Easiest: `./scripts/set-secrets.sh <hostname>` audits what's in the vault
against this table (read-only), `--fix` creates whatever is missing by prompting
for each value (hidden), and `--update` re-enters everything. See
[docs/deploy.md](docs/deploy.md).

Vault: **`PassCLI`**. One item per host and service, named `<hostname>-<service>`.
Each value is a **custom field named exactly like the variable** (same case: the
pass-cli docs contradict themselves on whether field names are case-sensitive).

| Host | Service | Variable | Reference | What it is | How to get it |
|---|---|---|---|---|---|
| headscale | newt | `NEWT_ID` | `pass://PassCLI/headscale-newt/NEWT_ID` | Newt site ID for the Pangolin tunnel | Pangolin dashboard: add a site of type Newt. The ID is shown with the secret. |
| headscale | newt | `NEWT_SECRET` | `pass://PassCLI/headscale-newt/NEWT_SECRET` | Newt site secret | Same Pangolin screen. It's shown once, so copy it straight into Proton Pass. |
| music | navidrome | `ND_PASSWORDENCRYPTIONKEY` | `pass://PassCLI/music-navidrome/ND_PASSWORDENCRYPTIONKEY` | Key Navidrome uses to encrypt stored user passwords (it otherwise uses a built-in default key) | Random 32 bytes, base64: `openssl rand -base64 32`. Set it before the first deploy. **Don't rotate it casually**: changing it after users exist may leave their stored passwords unreadable (unverified, check Navidrome's docs first). |

`immich` has no stored secrets at all, so its deploy doesn't ask for a token.
Headscale and Immich themselves need no secrets: Headscale generates its own keys in
`/var/lib/headscale`, and Immich talks to its local PostgreSQL over a Unix socket.

## Tailscale pre-auth keys: deliberately not stored

Headscale pre-auth keys are single-use and short-lived, so a stored key would
have expired by the next deploy. Instead, `deploy-lxc.sh` (after the rebuild) and
`join-tailnet.sh` mint one on the `headscale` container at the moment of joining:

```sh
headscale preauthkeys create --tags tag:services --expiration 10m
```

The key is pushed to `/var/lib/secrets/tailscale.env`, used once, and the file is
deleted whether or not the join worked. If minting isn't possible, the script prints
that command and asks for the key at a hidden prompt. A joined node keeps its
identity in `/var/lib/tailscale`. Re-join or reprovision with
`./scripts/join-tailnet.sh [--force] <host>`. Details: [docs/deploy.md](docs/deploy.md#tailnet-join).

## Rules

- Never put a value in a `.tmpl` file. A line is always `KEY={{ pass://PassCLI/<item>/<field> }}`.
- In Nix, refer to secret **paths** only: `EnvironmentFile`, `environmentFile`,
  `passwordFile` and other `*File` options. Never a Nix string, never
  `builtins.readFile`, never an option that takes the value itself.
  Anything Nix evaluates ends up world-readable in `/nix/store`.
- Config files that must embed a secret: keep a `${VAR}` template in the repo and
  render it at service start with `envsubst` into a 0700 `RuntimeDirectory`
  (pattern: `modules/tailscale.nix`).
