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
| headscale | tailscale | `TAILSCALE_AUTH_KEY` | `pass://PassCLI/headscale-tailscale/TAILSCALE_AUTH_KEY` | Headscale pre-auth key for this host's own Tailscale client | Set to `none` for the first deploy (Headscale doesn't exist yet). Afterwards, mint one on the headscale host (see below) and run `rotate-secrets.sh headscale`. |
| immich | tailscale | `TAILSCALE_AUTH_KEY` | `pass://PassCLI/immich-tailscale/TAILSCALE_AUTH_KEY` | Headscale pre-auth key | Mint on the headscale host (see below). |
| music | tailscale | `TAILSCALE_AUTH_KEY` | `pass://PassCLI/music-tailscale/TAILSCALE_AUTH_KEY` | Headscale pre-auth key | Mint on the headscale host (see below). |
| music | navidrome | `ND_PASSWORDENCRYPTIONKEY` | `pass://PassCLI/music-navidrome/ND_PASSWORDENCRYPTIONKEY` | Key Navidrome uses to encrypt stored user passwords (it otherwise uses a built-in default key) | Random 32 bytes, base64: `openssl rand -base64 32`. Set it before the first deploy. **Don't rotate it casually**: changing it after users exist may leave their stored passwords unreadable (unverified, check Navidrome's docs first). |

Hosts with no service secrets (`immich`) still have a Tailscale key. Headscale and
Immich themselves need no secrets: Headscale generates its own keys in
`/var/lib/headscale`, and Immich talks to its local PostgreSQL over a Unix socket.

## Minting a Headscale pre-auth key

On the headscale host (`ssh admin@headscale` or `pct enter <id>`):

```sh
sudo headscale users create infra      # once
sudo headscale users list              # note the user's ID
sudo headscale preauthkeys create --user <ID> --expiration 1h
```

Check `headscale preauthkeys create --help` on the host, since flags have changed
between Headscale releases. Prefer single-use, short-lived keys. A key is only used for the
first join: once a node is registered it stays registered, so a later expired key
does no harm. A redeployed (new) container needs a fresh key.

If the key is `none`, or `/var/lib/secrets/tailscale.env` is missing, the
autoconnect unit is skipped rather than failed.

## Rules

- Never put a value in a `.tmpl` file. A line is always `KEY={{ pass://PassCLI/<item>/<field> }}`.
- In Nix, refer to secret **paths** only: `EnvironmentFile`, `environmentFile`,
  `passwordFile` and other `*File` options. Never a Nix string, never
  `builtins.readFile`, never an option that takes the value itself.
  Anything Nix evaluates ends up world-readable in `/nix/store`.
- Config files that must embed a secret: keep a `${VAR}` template in the repo and
  render it at service start with `envsubst` into a 0700 `RuntimeDirectory`
  (pattern: `modules/tailscale.nix`).
