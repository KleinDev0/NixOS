# Secrets inventory

**This repo contains no secret values, plaintext or encrypted.** It holds only:

- the paths where secrets exist at runtime (`/var/lib/secrets/<service>.env`, root, 0600), and
- `pass://` references to where each value lives in Proton Pass.

`nixlxc deploy` and `nixlxc rotate` render `secrets/<hostname>/<service>.env.tmpl`
(plus the shared `secrets/common/*.env.tmpl`) with `pass-cli inject` and push the
result into the container. See [docs/deploy.md](docs/deploy.md).

## Proton Pass items to create

Easiest: run `nixlxc` and open the **Secrets** tab. It reads the item and field names
from the templates, shows every expected field with its state (present, missing,
placeholder, not hidden), and lets you fill in or change them one at a time, typed
hidden and saved right away. See [docs/deploy.md](docs/deploy.md).

Vault: **`PassCLI`**. One item per host and service, named `<hostname>-<service>`.
Each value is a **custom field named exactly like the variable** (same case: the
pass-cli docs contradict themselves on whether field names are case-sensitive).

**What each value is and where to get it** is written above its line in the
template (`# What:` / `# Get it:`), and nixlxc shows it right before asking for
the value. `# gen: base64-32` marks values it can generate for you (`ctrl+g` in the dashboard, `:gen` in line mode).
`# gen: certs-tab` marks a key that has to match a certificate. Only the **Certs** tab can make
it, so nixlxc never asks for it and refuses a value typed for it.

| Host | Service | Variable | Reference | Template |
|---|---|---|---|---|
| *(all hosts)* | admin-ssh | `ADMIN_SSH_KEY` | `pass://PassCLI/admin-ssh/ADMIN_SSH_KEY` | `secrets/common/admin-ssh.env.tmpl` |
| authentik | authentik | `AUTHENTIK_SECRET_KEY` | `pass://PassCLI/authentik-authentik/AUTHENTIK_SECRET_KEY` | `secrets/authentik/authentik.env.tmpl` (generate it) |
| authentik | authentik | `AUTHENTIK_BOOTSTRAP_PASSWORD` | `pass://PassCLI/authentik-authentik/AUTHENTIK_BOOTSTRAP_PASSWORD` | `secrets/authentik/authentik.env.tmpl` (generate it; only read on the first start) |
| authentik | newt | `PANGOLIN_ENDPOINT` | `pass://PassCLI/authentik-newt/PANGOLIN_ENDPOINT` | `secrets/authentik/newt.env.tmpl` |
| authentik | newt | `NEWT_ID` | `pass://PassCLI/authentik-newt/NEWT_ID` | `secrets/authentik/newt.env.tmpl` |
| authentik | newt | `NEWT_SECRET` | `pass://PassCLI/authentik-newt/NEWT_SECRET` | `secrets/authentik/newt.env.tmpl` |
| ca | step-ca-keys | `INTERMEDIATE_KEY_B64` | `pass://PassCLI/ca-step-ca-keys/INTERMEDIATE_KEY_B64` | `secrets/ca/step-ca-keys.env.tmpl` (made by the Certs tab) |
| gitea | gitea | `GITEA_ADMIN_PASSWORD` | `pass://PassCLI/gitea-gitea/GITEA_ADMIN_PASSWORD` | `secrets/gitea/gitea.env.tmpl` (generate it; only used to make the account) |
| headscale | headscale | `HEADSCALE_SERVER_URL` | `pass://PassCLI/headscale-headscale/HEADSCALE_SERVER_URL` | `secrets/headscale/headscale.env.tmpl` |
| headscale | headscale | `HEADSCALE_DNS_BASE_DOMAIN` | `pass://PassCLI/headscale-headscale/HEADSCALE_DNS_BASE_DOMAIN` | `secrets/headscale/headscale.env.tmpl` |
| headscale | headscale | `HEADSCALE_OIDC_ISSUER` | `pass://PassCLI/headscale-headscale/HEADSCALE_OIDC_ISSUER` | `secrets/headscale/headscale.env.tmpl` (`none` until Authentik is set up) |
| headscale | headscale | `HEADSCALE_OIDC_CLIENT_ID` | `pass://PassCLI/headscale-headscale/HEADSCALE_OIDC_CLIENT_ID` | `secrets/headscale/headscale.env.tmpl` (the same) |
| headscale | headscale | `HEADSCALE_OIDC_CLIENT_SECRET` | `pass://PassCLI/headscale-headscale/HEADSCALE_OIDC_CLIENT_SECRET` | `secrets/headscale/headscale.env.tmpl` (the same) |
| headscale | newt | `PANGOLIN_ENDPOINT` | `pass://PassCLI/headscale-newt/PANGOLIN_ENDPOINT` | `secrets/headscale/newt.env.tmpl` |
| headscale | newt | `NEWT_ID` | `pass://PassCLI/headscale-newt/NEWT_ID` | `secrets/headscale/newt.env.tmpl` |
| headscale | newt | `NEWT_SECRET` | `pass://PassCLI/headscale-newt/NEWT_SECRET` | `secrets/headscale/newt.env.tmpl` |
| music | navidrome | `ND_PASSWORDENCRYPTIONKEY` | `pass://PassCLI/music-navidrome/ND_PASSWORDENCRYPTIONKEY` | `secrets/music/navidrome.env.tmpl` (generate it; **don't rotate it casually**, see the template) |

**Domains live here too, not in the repo.** The repo is public, so the Headscale URL,
MagicDNS domain and Pangolin endpoint are stored in Proton Pass and applied at
runtime: Headscale reads `HEADSCALE_*` environment variables over its config file,
and Newt reads `PANGOLIN_ENDPOINT`. Nix holds only `.invalid` placeholders, and
Headscale refuses to start until the real values are present.

**Shared items** (`secrets/common/`) are rendered for every host. Right now that's
only `admin-ssh`, your SSH public key. Check or fill it on the **Secrets** tab
(`nixlxc secrets audit common`).
Headscale (apart from its login provider) and Immich need no secrets: Headscale generates its own keys in
`/var/lib/headscale`, and Immich talks to its local PostgreSQL over a Unix socket.

## The internal CA's keys

`nixlxc` makes them (the Certs tab) and nothing else should.

| Key | Where | If it leaks |
|---|---|---|
| Root key | Proton Pass, vault **`NixlxcRootCA`**, item `internal-ca-root`. Never on a server, in no template | Make a new root and install it on every device |
| Intermediate key | Proton Pass (`PassCLI`) and the `ca` container | The same: clients don't check for revocation |
| Services' keys | Only on the host that made them | That one name can be impersonated for up to 90 days |

The root has a vault of its own because access tokens reach one vault: don't grant the
deploy tokens access to it. Both CA certificates carry a name constraint, so a stolen key
is no use against any site outside our domain, on devices that check it.
`certs/*.pem` and `certs/root.cer` are public certificates, not secrets.

## Tailscale pre-auth keys: deliberately not stored

Headscale pre-auth keys are single-use and short-lived, so a stored key would
have expired by the next deploy. Instead, `nixlxc deploy` (before it creates the
container) and `nixlxc join` mint one on the `headscale` container, or ask you for one
if your Headscale URL leads to another server:

```sh
headscale preauthkeys create --tags tag:services --expiration 2h    # 10m for nixlxc join
```

The key is pushed to `/var/lib/secrets/tailscale-authkey`, used once, and the file is
deleted whether or not the join worked. If minting isn't possible, nixlxc prints
that command and asks for the key at a hidden prompt. A joined node keeps its
identity in `/var/lib/tailscale`. Re-join or reprovision with
`nixlxc join [--force] <host>`. Details: [docs/deploy.md](docs/deploy.md#tailnet-join).

## How secrets travel

- Tokens and values are typed at hidden prompts (twice for values), never echoed.
- No secret is ever a command-line argument (`ps` and endpoint monitoring see
  those), a log line or an error message. Values reach pass-cli as JSON on stdin;
  the pass-cli token reaches only `pass-cli login`, through its environment.
- Each run of nixlxc has its own Proton Pass login, which no other run uses. nixlxc
  always logs out and deletes it at the end. If a run was killed, the next start
  does that. If Proton can't be reached, the files are deleted and nixlxc tells you
  that Proton may still list the session. A `pass-cli login` you ran yourself is
  separate: end it with `pass-cli logout`.
- Rendered files exist only in a private 0700 directory on tmpfs
  (`$XDG_RUNTIME_DIR` or `/dev/shm`) on the dev box, removed on every exit
  including Ctrl-C. They reach the container over SSH **stdin** into a private
  temp file on the node, then `pct push` (root, 0600), and that temp file is
  removed whatever happens.
- pass-cli reads comment-free copies of the templates, so help comments never
  reach it.

## Rules

- Never put a value in a `.tmpl` file. A value line is always
  `KEY={{ pass://PassCLI/<item>/<field> }}`, optionally preceded by
  `# What:`, `# Get it:` and `# gen:` lines (`base64-32` or `certs-tab`; no domains or names in them).
- In Nix, refer to secret **paths** only: `EnvironmentFile`, `environmentFile`,
  `passwordFile` and other `*File` options. Never a Nix string, never
  `builtins.readFile`, never an option that takes the value itself.
  Anything Nix evaluates ends up world-readable in `/nix/store`.
- Config files that must embed a secret: keep a `${VAR}` template in the repo and
  render it at service start with `envsubst` into a 0700 `RuntimeDirectory`
  (or, if the app reads settings from env vars like Headscale does, just use
  the env file: see `hosts/headscale/default.nix`).
