# Deploying NixOS LXC containers on Proxmox

One command, from any node in the cluster:

```sh
./scripts/deploy-lxc.sh            # menu: pick from the hosts not yet deployed
./scripts/deploy-lxc.sh immich     # or name them
```

It lists every host in the repo with its status **across the whole cluster**.
Hosts that already exist (even if migrated to another node) can't be picked, so
nothing is deployed twice. For the chosen hosts it checks everything that doesn't
need a secret (template, NAS mounts), then asks once (hidden) for a Proton Pass
token and renders all their secrets. Only after that succeeds does it create the
containers, push the secrets in, and switch each to `nixosConfigurations.<hostname>`.
A bad token or a wrong reference stops it before anything is created.

Secret inventory: [SECRETS.md](../SECRETS.md).

---

## 1. One-time setup

### Proxmox host requirements

- Proxmox VE with `devN` passthrough for containers (`pct create --dev0`). Proxmox
  added this in 8.1, as far as I know. On older versions, add `/dev/net/tun` by hand
  with `lxc.cgroup2.devices.allow` / `lxc.mount.entry`.
- `/dev/net/tun` exists on the host (Tailscale needs it in every container).
- `git`, `curl`, `jq` and `nfs-common` installed (`apt install git curl jq nfs-common`).
- In a cluster: the standard root SSH between nodes (Proxmox sets it up), which the
  scripts use to reach containers on other nodes.

### Install pass-cli on the Proxmox host

From the [installation docs](https://protonpass.github.io/pass-cli/get-started/installation/):

```sh
curl -fsSL https://proton.me/download/pass-cli/install.sh | bash
pass-cli --version
```

If you'd rather not pipe a script into bash, the same page documents a manual install:
download the binary listed in `https://proton.me/download/pass-cli/versions.json`,
check its sha256, then `chmod +x` it and put it in your `PATH`.

Don't log in on the Proxmox host. The scripts log in on every run, with a
session that lives only in `/dev/shm` and is logged out and deleted on exit.

### Create the vault and two access tokens

There are two tokens on purpose. The deploy token can only **read**. Writing
needs a separate **editor** token that you mint only when you change secrets.

On your **workstation** (not the Proxmox host), log in to pass-cli as yourself:

```sh
pass-cli vault create --name PassCLI           # or create it in the Proton Pass app

# Read-only, used by deploy-lxc.sh / rotate-secrets.sh on the Proxmox host
pass-cli pat create --name proxmox-deploy --expiration 3m
pass-cli pat access grant --personal-access-token-name proxmox-deploy \
  --vault-name PassCLI --role viewer

# Read-write, used only by set-secrets.sh. Short-lived; mint it when needed.
pass-cli pat create --name secrets-editor --expiration 1h
pass-cli pat access grant --personal-access-token-name secrets-editor \
  --vault-name PassCLI --role editor
```

Each token is shown **once**. Store the deploy token in a *different* vault (not
`PassCLI`), so the token can't read itself. Expiry is mandatory (`1h`…`1y`). Renew
with `pass-cli pat renew` (the old token stops working at once).

You don't need to remember any of this: every script prints these instructions,
for the role it needs (viewer or editor), right before it asks for the token.

### Fill and check the vault: `set-secrets.sh`

Rather than creating items by hand, let the script do it. It reads the item and
field names from `secrets/<host>/*.env.tmpl`, so they always match what the
deploy reads. **By default it only audits** and changes nothing:

```sh
./scripts/set-secrets.sh headscale                  # AUDIT: report only (viewer token is enough)
./scripts/set-secrets.sh --fix headscale            # create missing items, fill missing/empty fields
./scripts/set-secrets.sh --update music navidrome   # re-enter every field of one item
```

The audit reports, per item:

| Status / finding | Meaning | Repair |
|---|---|---|
| `MISSING` | item doesn't exist | `--fix` |
| `DUPLICATE` | several items share the title, so deploys pick one at random | delete the extras in Proton Pass (the IDs are listed) |
| field missing or empty | checked one field at a time with `pass-cli inject`, exactly like a deploy | `--fix` |
| stored as `text`, not hidden | right name, but the value is visible in the app | `--update` (Enter keeps the value) |
| stale fields | fields on the item the template no longer uses | `--update` drops them |
| placeholder `none` | informational: a value marked as not set yet | set the real value with `--update` |

The field-type and stale-field checks read `pass-cli item view --output json`.
The docs don't describe that JSON, so these checks are best-effort, and the audit
says "not checked" if it can't parse it. Exit status: `0` all OK, `1` issues found.

How writes work:

- Write modes need the **editor** token. Each value is typed at a hidden prompt,
  twice. Type `:gen` for 32 random bytes (base64).
- `--fix` asks only for what's missing or empty and keeps everything else.
  `--update` asks for every field. Press Enter to keep a field's current value
  (still re-stored cleanly as hidden).
- Items are **re-created**: the new item first, then the old one is permanently
  deleted, after you confirm. `pass-cli item update` only takes values as
  command-line arguments, which `ps` and endpoint monitoring can see. The script
  never puts a value in a process argument (values go to pass-cli as JSON on stdin).
- Afterwards every field is read back with `pass-cli inject` and compared.
- It runs anywhere with pass-cli, `jq` and `/dev/shm` (Linux). No root or Proxmox needed.

Then push changes into running containers with `rotate-secrets.sh <host>`.

### Build the template and upload it

On a machine with Nix and flakes (e.g. the dev box), from this repo:

```sh
nix build .#lxc-template
ls result/tarball/            # nixos-image-lxc-proxmox-<version>.tar.xz
scp result/tarball/*.tar.xz \
  root@<proxmox>:/var/lib/vz/template/cache/nixos-lxc-template.tar.xz
```

`/var/lib/vz/template/cache/` is the `local` storage's template directory, so the
scripts' default `TEMPLATE=local:vztmpl/nixos-lxc-template.tar.xz` finds it.
Rebuild and re-upload it now and then. The template only needs to boot and run
`nixos-rebuild`, because each container switches to its own config straight away.

> Your SSH public key isn't baked into the template (or any host). Every deploy
> installs it from the Proton Pass item `admin-ssh`.

### Clone the repo on the Proxmox host

```sh
git clone https://github.com/KleinDev0/NixOS.git /root/nixos-configs
```

The repo is public, so containers build straight from
`github:KleinDev0/NixOS/<commit>#<host>`, the exact commit you have checked out.
That commit must be pushed. The scripts refuse uncommitted changes. If the repo
ever goes private, the script detects it and instead tars this checkout
(`git archive HEAD`, no `.git`) into the container and builds from that.
No GitHub credential ever goes into a container. Note: nightly auto-upgrade
pulls `site.flakeUrl` from GitHub, so it would stop working on a private repo.

Clone it on any one node. The scripts work cluster-wide from there.

### NAS storage (TrueNAS)

App data lives on the NAS, one dataset per app under a parent dataset called
`data`. Each dataset is mounted on **every** Proxmox node at `/mnt/nas/<app>`
and bind-mounted into its container. Nothing appears in the Proxmox storage menu.

| App | NAS dataset | Node mount | In the container | NFS share: Mapall User / Group |
|---|---|---|---|---|
| Immich | `<pool>/data/immich` | `/mnt/nas/immich` | `/var/lib/immich` (read-write) | `102001` / `102001` |
| Navidrome | `<pool>/data/navidrome` (music library) | `/mnt/nas/navidrome` | `/srv/music` (read-only) | `102002` / `102002` |

Why 102001: the containers are unprivileged, so a uid N inside is uid 100000+N
outside. Immich runs as uid 2001 and Navidrome as 2002, pinned in Nix so they
never change.

**On TrueNAS, once per app:**

1. Create the child dataset under `data` with the **Generic** preset (not SMB:
   that makes names case-insensitive and uses Windows-style permissions).
2. Set the dataset's owner to the same numeric IDs as in the table, mode `0700`
   for Immich. TrueNAS doesn't need users with those names. The Navidrome library
   only has to be readable (world-readable is fine).
3. Add an **NFS share** for that dataset:
   - **Mapall User** and **Mapall Group**: the IDs from the table. Required:
     see *Why Mapall* below.
   - **Hosts / Networks**: only your Proxmox nodes' addresses. With Mapall,
     anything allowed to mount the share gets the app's full access to it.
   - Navidrome: tick **Read Only** too (the container mount is read-only anyway).
4. Create the marker file at the dataset's root: `touch .nas` (e.g. from the
   TrueNAS shell: `touch /mnt/<pool>/data/immich/.nas`). Apps refuse to start
   without it, so an unmounted (empty) folder is never mistaken for your data.

**Why Mapall.** NFS checks access by the uid the client sends, and two things
check the share as root, not as the app:

- `deploy-lxc.sh` and `setup-nas.sh` look for `.nas` as root on the node. TrueNAS
  squashes root to `nobody` by default, which can't look inside a `0700` directory.
- systemd in the container checks `.nas` before starting the app (Immich's
  `AssertPathExists`). Container root reaches the NAS as uid 100000.

Both would fail with owner-only permissions, and Immich would refuse to start.
Mapall makes every request from the nodes count as the app's uid, so the checks
and the app all work, and anything written lands owned by the app.
(Not tested against TrueNAS yet: if `setup-nas.sh --check` reports
"no .nas marker", check the Mapall settings first.)

**On Proxmox, once for the whole cluster:**

```sh
cat > /etc/nas.conf <<'EOF'
NAS_SERVER=<NAS LAN address or local DNS name>
NAS_EXPORT_BASE=/mnt/<pool>/data
# NFS_OPTIONS=nfsvers=4,hard,noatime     (default)
EOF
./scripts/setup-nas.sh          # installs and mounts on every online node, then reports
./scripts/setup-nas.sh --check  # report only
```

`/etc/nas.conf` stays on that node and out of the repo. The list of datasets
comes from the repo (every `/mnt/nas/<app>` in `hosts/*/container.conf`). The
mounts are systemd units ordered before Proxmox starts guests at boot.
Re-run the script after adding an app or a node. It's safe to repeat.

Use the NAS's **LAN** address, not MagicDNS. Headscale runs in this cluster, so
storage over the tailnet would make every NAS mount depend on Headscale (and on
boot order), and add encryption overhead on a link that never leaves your LAN.

**Moving your existing data in:** deploy first, then stop the app
(`systemctl stop immich-server` in the container), copy the data into the dataset
on the NAS, and start it again. Data copied through the NFS mount gets the right
owner automatically. If you copy on TrueNAS itself, `chown -R` it to the IDs in
the table afterwards. Immich's database is on the
container's own disk, not the NAS, so restore its database dump inside the container.

## 2. Deploying a container

```sh
cd /root/nixos-configs && git pull
./scripts/deploy-lxc.sh
```

```
  Deployable hosts (status across the whole cluster):

     -   headscale      deployed: CT 100 on pve2 (running)
     1)  immich         not deployed
     2)  music          not deployed

  Deploy which? Numbers (e.g. 1 3), 'a' = all not deployed, Enter = cancel:
```

The script:

1. lists every host and its status across the cluster (`pvesh /cluster/resources`).
   Deployed hosts can't be selected. Named hosts that already exist are skipped.
2. checks the template and that each host's NAS mounts are mounted **with their
   `.nas` marker** on this node, before asking for anything
3. asks once for the token, logs in to pass-cli (session in `/dev/shm`) and renders
   every selected host's `secrets/<host>/*.env.tmpl`, plus the shared
   `secrets/common/` ones (the admin SSH key). It checks that every reference
   resolved to a non-empty value, and stops if the admin key didn't render.
4. per host (headscale first): `pct create` on this node with the next free ID,
   `--ostype unmanaged --unprivileged 1 --features nesting=1`, sized from
   `hosts/<host>/container.conf`; starts it and waits until DNS works inside
5. pushes each secret to `/var/lib/secrets/<service>.env` (0600, root)
6. runs `nixos-rebuild switch --flake …#<host>` inside the container
7. installs the admin SSH key (re-runs the `admin-ssh` unit) and **stops if no key
   was installed**. NixOS's own "nobody can log in" check is off because the key
   isn't in Nix, so this is what replaces it
8. joins the tailnet with a freshly minted single-use key (see [Tailnet join](#tailnet-join))

Every host gets at least the shared `admin-ssh` item (your SSH public key), so
every deploy asks for the token once.
If the rebuild fails, the container is left running for inspection. The script
prints the `pct enter` / `pct destroy` commands. A failed tailnet join only warns,
because the container works without it. Fix it later with `join-tailnet.sh`.

### Tailnet join

Headscale pre-auth keys are single-use and short-lived, and any stored key would
have expired by the next deploy. So **no Tailscale key is stored anywhere**: not in
Proton Pass, not in the repo. At join time the script:

1. mints a key on the `headscale` container, on whichever node it runs:
   `headscale preauthkeys create --tags tag:services --expiration 10m`
   (single-use, because `--reusable` is never passed). The tag puts every server in
   the `tag:services` group, and a tagged key needs no `--user`.
2. reads the Headscale URL from the `headscale` container's runtime config
   (`/var/lib/secrets/headscale.env`), so the domain is never in the repo
3. pushes the key to `/var/lib/secrets/tailscale-authkey` and runs
   `tailscale up --login-server=<url> --auth-key=file:<that file> --ssh` (passing the
   key as a file path keeps it out of process arguments)
4. **deletes the key file**, whether or not the join worked. The node keeps its identity
   and control server in `/var/lib/tailscale`, so it never needs a key or the URL
   again unless it's removed from Headscale.

If minting isn't possible (no `headscale` container in the cluster, or it's not
running), the script asks for the Headscale URL. It then prints the exact
`headscale preauthkeys create …` command to run and asks for the key at a hidden
prompt. Press Enter at either prompt to skip.

Re-join, or reprovision, at any time:

```sh
./scripts/join-tailnet.sh music            # joins only if not already on the tailnet
./scripts/join-tailnet.sh --force music    # log out and re-register
```

If you add an ACL policy to Headscale later, give `tag:services` an owner in
`tagOwners`, or tagged keys may be refused. With no policy (the current setup)
they work as-is.

**Networking:** with `--ostype unmanaged`, Proxmox doesn't configure networking
inside the container, so NixOS runs DHCP on `eth0` (`modules/lxc.nix`). For a
stable address, set `HWADDR` in `container.conf` and add a DHCP reservation.

**Bind mounts** (`MP0=` in `container.conf`): see [NAS storage](#nas-storage-truenas).
NAS mounts always carry `shared=1` so the container can be migrated.

### Tailscale SSH needs a Headscale policy (off for now)

Every host runs `tailscale up --ssh`, but Headscale ships no SSH rules unless its
policy has an `ssh` section. With no policy, it sends every node an empty rule
list and Tailscale SSH refuses all connections. (Read in the pinned Headscale
0.29.9 source, `hscontrol/policy/v2/filter.go`.) Until then, use OpenSSH
(`ssh admin@<host>`, also over the tailnet), which works either way.

To turn it on, a policy like this works. It passed `headscale policy check` on
the pinned version:

```json
{
  "tagOwners": { "tag:services": [] },
  "ssh": [
    { "action": "accept", "src": ["autogroup:member"], "dst": ["tag:services"], "users": ["admin"] }
  ]
}
```

- It has no `acls` or `grants`, so Headscale keeps allowing all traffic between
  nodes, as it does today. Adding either one switches to deny-by-default.
- `tag:services` must stay in `tagOwners`, or minting tagged pre-auth keys fails.
- **Think about who this lets in.** Any device of any Headscale user gets a shell
  as `admin`, without an SSH key. `admin` has passwordless sudo, so that is root
  on every server.

To apply it, save it as `hosts/headscale/policy.hujson` and set
`services.headscale.settings.policy = { mode = "file"; path = ./policy.hujson; };`.
It names no domains or people, so it can live in the repo.

### First rollout order

1. `./scripts/deploy-lxc.sh headscale`. Its own tailnet join may fail, because
   Headscale isn't reachable through Pangolin yet. That's expected and only warns.
2. In Pangolin, on the site Newt connected as, add an **HTTP resource** for your
   Headscale domain, targeting `127.0.0.1:8080`, with **SSO / authentication off**
   (Tailscale clients can't do browser SSO). Check that the Headscale URL now answers.
   (This is done in the UI on purpose: declaring it in Nix would put the domain in the repo.)
3. `./scripts/join-tailnet.sh headscale` (joins Headscale's own Tailscale client).
4. Deploy `immich` and `music`. They join automatically with keys minted on `headscale`.

### Moving a container to another node

Use Proxmox's own migration. Nothing in this repo needs re-running:

```sh
pct migrate <vmid> <target-node> --restart     # or Migrate in the UI
```

- **Restart migration, not live:** containers can't be live-migrated, so expect
  a short stop and start. The root disk is copied if it's on local storage.
- **NAS mounts:** they're marked `shared=1`, which tells Proxmox the path exists
  on every node, so it allows the migration. `setup-nas.sh` makes that true by
  mounting every NAS dataset on every node.
- **Travels with the container:** the Tailscale identity, `/var/lib/secrets`, the
  MAC address (so a DHCP reservation still matches), and the uid mapping (the same
  on every node). The container stays on the tailnet under the same name.
- **The scripts follow it:** `deploy-lxc.sh` shows it as deployed on its new node
  and won't deploy it again, and `rotate-secrets.sh` / `join-tailnet.sh` find it
  wherever it is. They run commands over the cluster's own root SSH between nodes.
- **The target node needs:** the same bridge (`vmbr0`, or `BRIDGE` in `container.conf`)
  and `/dev/net/tun`. Both are standard.
- **HA** (automatic restart on another node after a failure) additionally needs
  the root disk on shared storage (e.g. Ceph). With `local-lvm`, migrate by hand.

## 3. Rotating a secret

1. Update the value: `./scripts/set-secrets.sh --update <hostname> [service]`
   (or edit it in the Proton Pass app). Then `./scripts/set-secrets.sh <hostname>` to audit.
2. On the Proxmox host:

   ```sh
   ./scripts/rotate-secrets.sh <hostname>
   ```

This re-renders **all** of that host's templates, pushes them in, and restarts the
units that read them (systemd only reads an `EnvironmentFile` when a unit starts).
Service-to-unit mapping is in `units_for_service` in `scripts/lib/common.sh`
(`<service>` restarts `<service>.service`). Tailscale keys aren't rotated: they're
minted per join (`join-tailnet.sh`).

## 4. Checklists

### Adding a new host

- [ ] `hosts/<name>/default.nix` with the service config. Pin its primary package
      with a new `nixpkgs-<name>` input in `flake.nix` and `site.pinnedPkgs` in `modules/base.nix`.
- [ ] Add `<name> = { };` to `hosts` in `flake.nix`.
- [ ] Open service ports only on `tailscale0`: `networking.firewall.interfaces.tailscale0.allowedTCPPorts`.
- [ ] `hosts/<name>/container.conf` with sizing (keys: `scripts/lib/common.sh`).
- [ ] If it keeps data on the NAS:
  - [ ] `MP0=/mnt/nas/<app>,mp=<path>,shared=1` (add `ro=1` if it only reads)
  - [ ] pin the service's uid/gid in `default.nix` (next free: 2003)
  - [ ] `site.nas.<app> = { path = ...; units = [ ... ]; };` (the marker guard)
  - [ ] on TrueNAS: child dataset under `data`, owner `100000+uid`, NFS share, `touch .nas`
  - [ ] `./scripts/setup-nas.sh` after pushing (mounts it on every node)
- [ ] Tailscale needs nothing: the deploy mints a single-use key and joins automatically.
- [ ] If the service has secrets: `secrets/<name>/<service>.env.tmpl`, then
      `./scripts/set-secrets.sh --fix <name>` and audit. Update SECRETS.md.
- [ ] `nix flake check`. Commit and push. Then `deploy-lxc.sh <name>` on the Proxmox host.

### Adding a secret to a service

- [ ] Point the module at `"${config.site.secretsDir}/<service>.env"`. Use its
      `environmentFile` / `*File` option if it has one, otherwise
      `systemd.services.<unit>.serviceConfig.EnvironmentFile`.
- [ ] If the app needs the secret inside a config file: keep a `${VAR}` template
      in the repo and render it with `envsubst` in `ExecStartPre` into a 0700
      `RuntimeDirectory` (as a script file: systemd expands `$VARS` in `Exec*=` lines).
      If the app reads settings from env vars (Headscale does), the env file alone is enough.
- [ ] `secrets/<host>/<service>.env.tmpl` line: `VAR={{ pass://PassCLI/<host>-<service>/VAR }}`.
- [ ] If the unit isn't `<service>.service`, add it to `units_for_service`.
- [ ] `./scripts/set-secrets.sh <host> <service>`: the audit reports the new field as missing.
      Then `--fix` to fill it. Add a row to SECRETS.md.
- [ ] Never: a value in the repo, a Nix string, `builtins.readFile`, or an option that takes the value itself.
