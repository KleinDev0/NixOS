# Deploying NixOS LXC containers on Proxmox

Everything runs from your **dev box** (any Linux machine with Nix and flakes),
with one guided tool, `nixlxc`:

```sh
git clone https://github.com/KleinDev0/NixOS.git nixos-configs
cd nixos-configs
nix develop          # nixlxc, pass-cli, ssh, git (nothing installed into the system)
nixlxc               # guided menu
```

The menu lists what you can do, and every step picks from lists: hosts,
nodes, secrets and fields are all read from the repo, so you never type a host,
item or field name. Every action that writes (to Proton Pass or to Proxmox)
shows what it will do and asks first. The same steps work as commands for
scripting (`nixlxc help`):

```sh
nixlxc status                        # every host's container across the cluster
nixlxc deploy [--node N] [host...]   # no host: choose from a list
nixlxc secrets audit|fix|update [host|common|all] [service...]
nixlxc rotate <host>
nixlxc join [--force] <host>
nixlxc nas [--check]
nixlxc setup                         # your local settings
```

`nixlxc` drives Proxmox over **root SSH** using your normal `ssh` (one shared
connection per node for speed). **Nothing is installed on Proxmox**: no Nix, no
pass-cli, no jq.

Secret inventory: [SECRETS.md](../SECRETS.md).

---

## 1. One-time setup

### Proxmox requirements

- Root SSH from the dev box to one node (your **entry node**). You don't need
  an SSH key: `ssh` asks for the node's root password, once per node per run,
  and every later command reuses that connection. The password is typed into
  `ssh` itself, so `nixlxc` never sees or stores it. This needs
  `PermitRootLogin yes` on the nodes, which is Proxmox's default. If your
  public key is in `/root/.ssh/authorized_keys` (Proxmox keeps that file
  cluster-wide), `ssh` uses it and doesn't ask.
- Other nodes are reached **through** the entry node's open connection, by
  their cluster node names, so the entry node must resolve those names. Each
  one asks for its own root password the first time it's used in a run.
- Without a terminal (scripts, cron) nothing can be asked, so only key logins
  work there.
- Host keys are checked as usual. The first time you connect to a node, `ssh`
  shows its fingerprint and asks whether to trust it. Compare it with the
  node's (Proxmox UI > node > Shell:
  `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub`) before answering yes.
  `nixlxc` never turns host key checking off.
- Proxmox VE with `devN` passthrough for containers (`pct create --dev0`). Proxmox
  added this in 8.1, as far as I know. On older versions, add `/dev/net/tun` by hand
  with `lxc.cgroup2.devices.allow` / `lxc.mount.entry`.
- `/dev/net/tun` on every node (Tailscale needs it in every container). The
  deploy checks it on the target node.
- For NAS-backed apps: an NFS client on every node (`mount.nfs`). As far as I
  know Proxmox VE ships `nfs-common` already (unverified); `nixlxc nas` checks
  and tells you to `apt install nfs-common` if it's missing.

### Your local settings: `nixlxc setup`

Things that identify your infrastructure (the entry node, the NAS address) are
**not in the repo** (it's public). They live in
`${XDG_CONFIG_HOME:-~/.config}/nixlxc/config` (mode 0600) on the dev box.
`nixlxc setup` walks you through it, and the first command that needs it runs
setup for you. The file is `KEY=VALUE`, parsed, never sourced:

```sh
PVE_HOST=<entry node: host name, address or ~/.ssh/config alias>
NAS_SERVER=<NAS LAN address or local DNS name>     # optional; a bare host, no https://
NAS_EXPORT_BASE=/mnt/<pool>/data                   # the "data" parent dataset
NFS_OPTIONS=nfsvers=4,hard,noatime                 # default
NAS_PATH_NAVIDROME=/mnt/<pool>/media/music         # optional, per app (see NAS storage)
```

### pass-cli

`nix develop` provides it (`proton-pass-cli` from the same stable nixpkgs).
Don't log in to it for nixlxc: every run logs in with a token, in a session
that lives only in a private directory on tmpfs (`$XDG_RUNTIME_DIR` or
`/dev/shm`), and is logged out and wiped on exit, including Ctrl-C.

### Create the vault and two access tokens

There are two tokens on purpose. The deploy token can only **read**. Writing
needs a separate **editor** token that you mint only when you change secrets.

Logged in to pass-cli as yourself (in another terminal, `pass-cli login`):

```sh
pass-cli vault create --name PassCLI           # or create it in the Proton Pass app

# Read-only, used by deploy / rotate / audit
pass-cli pat create --name proxmox-deploy --expiration 3m
pass-cli pat access grant --personal-access-token-name proxmox-deploy \
  --vault-name PassCLI --role viewer

# Read-write, used only to fill in or change secrets. Short-lived; mint it when needed.
pass-cli pat create --name secrets-editor --expiration 1h
pass-cli pat access grant --personal-access-token-name secrets-editor \
  --vault-name PassCLI --role editor
```

Each token is shown **once**. Store the deploy token in a *different* vault (not
`PassCLI`), so the token can't read itself. Expiry is mandatory (`1h`…`1y`). Renew
with `pass-cli pat renew` (the old token stops working at once).

You don't need to remember any of this: nixlxc prints these instructions, for
the role it needs (viewer or editor), right before it asks for the token. The
token is read at a hidden prompt and handed only to `pass-cli login` through
that one process's environment: never a command-line argument, a file or a log.

### Fill and check the vault: Secrets

Choose **Secrets** in the menu (or `nixlxc secrets`). Pick what to look at
(a host, *common* = shared by every host, or *everything*), then *Check only*
(viewer token, changes nothing) or *Check and fix* (editor token).

It shows every field the templates expect, with its status:

```
    Item (vault/title)           Field                        Status
    ------------------           -----                        ------
    PassCLI/headscale-newt       PANGOLIN_ENDPOINT            OK
                                 NEWT_ID                      OK
                                 NEWT_SECRET                  missing or empty
    PassCLI/admin-ssh            ADMIN_SSH_KEY                OK
```

| Status / finding | Meaning | Repair |
|---|---|---|
| `MISSING` | item doesn't exist | *Fill in what's missing* (`secrets fix`) |
| `DUPLICATE` | several items share the title, so deploys pick one at random | delete the extras in Proton Pass (the IDs are listed) |
| `missing or empty` | checked one field at a time with `pass-cli inject`, exactly like a deploy | *Fill in what's missing* |
| `placeholder` | informational: a value marked as not set yet (`none`) | *Change chosen fields* |
| stored as `text`, not hidden | right name, but the value is visible in the app | *Change chosen fields* (`secrets update`); Enter keeps the value |
| stale fields | fields on the item the template no longer uses | `secrets update` drops them |

The field-type and stale-field checks read `pass-cli item view --output json`.
The docs don't describe that JSON, so these checks are best-effort, and the audit
says "not checked" if it can't parse it. `nixlxc secrets audit` exits `0` when
everything is OK, `1` when it found issues.

Then, with the editor token, *Fill in what's missing* asks only for those, and
*Change chosen fields* lets you pick fields from a list. Before each value it
shows what the value is and where to get it (from the `# What:` / `# Get it:`
lines in the template). Values are typed at a hidden prompt, twice; where the
template allows it (`# gen: base64-32`), `:gen` makes 32 random bytes (base64).
Enter keeps a field's current value.

How writes work:

- Items are **re-created**: the new item first, then the old one is permanently
  deleted, after you confirm. `pass-cli item update` only takes values as
  command-line arguments, which `ps` and endpoint monitoring can see. nixlxc never
  puts a value in a process argument (values go to pass-cli as JSON on stdin).
- Afterwards every field is read back with `pass-cli inject` and compared.

Then push changes into running containers with **Rotate secrets** (`nixlxc rotate <host>`).

### Build the template and upload it

On the dev box, from this repo:

```sh
nix build .#lxc-template
ls result/tarball/            # nixos-image-lxc-proxmox-<version>.tar.xz
scp result/tarball/*.tar.xz \
  root@<proxmox>:/var/lib/vz/template/cache/nixos-lxc-template.tar.xz
```

`/var/lib/vz/template/cache/` is the `local` storage's template directory, so the
default `TEMPLATE=local:vztmpl/nixos-lxc-template.tar.xz` finds it. Upload it to
every node you deploy on (local storage is per node; the deploy checks it with
`pvesm path` on the target node). Rebuild and re-upload it now and then. The
template only needs to boot and run `nixos-rebuild`, because each container
switches to its own config straight away.

> Your SSH public key isn't baked into the template (or any host). Every deploy
> installs it from the Proton Pass item `admin-ssh`.

### Where containers build from

The repo is public, so containers build straight from
`github:KleinDev0/NixOS/<commit>#<host>`, the exact commit you have checked out
on the dev box. That commit must be pushed, and nixlxc refuses uncommitted
changes. If the repo ever goes private, nixlxc detects it (an anonymous
`git ls-remote`) and instead streams `git archive HEAD` (tracked files only, no
`.git`) into the container and builds from that. No GitHub credential ever goes
into a container. Note: nightly auto-upgrade pulls `site.flakeUrl` from GitHub,
so it would stop working on a private repo.

### NAS storage (TrueNAS)

App data lives on the NAS. By default it is one dataset per app under a parent
dataset called `data`, exported as `NAS_EXPORT_BASE/<app>` (for example
`/mnt/<pool>/data/immich`). An app whose data already lives somewhere else on
the NAS can keep it there: give it its own export path (see *Per-app export
paths* below). Either way, each dataset is mounted on **every** Proxmox node at `/mnt/nas/<app>`
and bind-mounted into its container. Nothing appears in the Proxmox storage menu.

| App | NAS dataset | Node mount | In the container | NFS share: Mapall User / Group |
|---|---|---|---|---|
| Immich | `<pool>/data/immich` | `/mnt/nas/immich` | `/var/lib/immich` (read-write) | `102001` / `102001` |
| Navidrome | `<pool>/data/navidrome` (music library) | `/mnt/nas/navidrome` | `/srv/music` (read-only) | `102002` / `102002` |

Why 102001: the containers are unprivileged, so a uid N inside is uid 100000+N
outside. Immich runs as uid 2001 and Navidrome as 2002, pinned in Nix so they
never change.

**On TrueNAS, once per app:**

1. Create the child dataset under `data` (or wherever you keep it, see
   *Per-app export paths*) with the **Generic** preset (not SMB:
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

- `nixlxc deploy` and `nixlxc nas` look for `.nas` as root on the node. TrueNAS
  squashes root to `nobody` by default, which can't look inside a `0700` directory.
- systemd in the container checks `.nas` before starting the app (Immich's
  `AssertPathExists`). Container root reaches the NAS as uid 100000.

Both would fail with owner-only permissions, and Immich would refuse to start.
Mapall makes every request from the nodes count as the app's uid, so the checks
and the app all work, and anything written lands owned by the app.
(Not tested against TrueNAS yet: if `nixlxc nas --check` reports
"NO MARKER", check the Mapall settings first.)

**On Proxmox, once for the whole cluster:** set the NAS address with
`nixlxc setup`, then choose **NAS mounts** in the menu (or run it directly):

```sh
nixlxc nas          # installs and mounts on every online node, then reports
nixlxc nas --check  # report only
```

The list of datasets comes from the repo (every `/mnt/nas/<app>` in
`hosts/*/container.conf`). nixlxc writes one systemd `.mount` unit per dataset
(`Before=pve-guests.service`, `_netdev`, `WantedBy=remote-fs.target`) to every
online node over SSH, enables and starts it, and reports per node whether each
dataset is mounted and has its marker. Offline nodes are listed with a warning.
Re-run it after adding an app or a node. It's safe to repeat.

**Per-app export paths.** In **Settings** (`nixlxc setup`), after the NAS
address and base path, nixlxc lists every NAS app from the repo with the export
it will mount, marked *default* (`<base>/<app>`) or *custom*. Pick an app to
give it its own path (for example a music library at `/mnt/<pool>/media/music`),
or to reset it to the default. It is saved in your local settings only, as
`NAS_PATH_<APP>=<path>` (the app name in capitals, e.g. `NAS_PATH_NAVIDROME`),
never in the repo. `nixlxc nas` prints each app's source before it does
anything, writes each unit's `What=` from it, and warns about a `NAS_PATH_`
setting for an app no host uses (it is kept and ignored).

Wherever an app's data lives, its share needs the same setup as above: an
NFS share with that app's **Mapall** User/Group, **Hosts / Networks** limited to
your Proxmox nodes, **Read Only** where the app only reads, and the `.nas`
marker at the root of the exported path. The mount point on the nodes (and in
the container) doesn't change: it is always `/mnt/nas/<app>`.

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
cd nixos-configs && git pull
nix develop
nixlxc            # then: Deploy
```

```
  Which hosts would you like to deploy? (Hosts that are already deployed can't be picked.)

    -    headscale  deployed as container 100 on pve2 (running)
    1)   immich     not deployed
    2)   music      not deployed

  You can pick several, like "1 3" or "1-3", or type "a" for all of them.
  Enter your choice, press Enter to go back, or q to quit:
```

Then it asks which node to create them on (pressing Enter picks your entry node).
`nixlxc deploy immich` deploys on the entry node, `--node <node>` picks another.

nixlxc:

1. lists every host and its status across the cluster (`pvesh /cluster/resources`).
   Deployed hosts can't be selected. Named hosts that already exist are skipped,
   and two containers with the same name are an error.
2. decides the build source (see above) and checks, on the target node, the
   template and that each host's NAS mounts are mounted **with their `.nas`
   marker**, before asking for anything. Then it shows the plan and asks once.
3. asks once for the token, logs in to pass-cli and renders every selected
   host's `secrets/<host>/*.env.tmpl`, plus the shared `secrets/common/` ones
   (the admin SSH key), from comment-free copies of the templates. It checks
   that every reference resolved to a non-empty value, and stops if the admin
   key didn't render. **Nothing has been created yet.**
4. per host (headscale first): checks again that no container with that name
   appeared meanwhile, then `pct create` with the next free ID,
   `--ostype unmanaged --unprivileged 1 --features nesting=1`, sized from
   `hosts/<host>/container.conf`; starts it and waits until DNS works inside
5. pushes each secret to `/var/lib/secrets/<service>.env` (0600, root). The
   content goes over SSH **stdin** into a private temp file on the node, then
   `pct push`, and the temp file is removed whatever happens.
6. runs `nixos-rebuild switch --flake …#<host>` inside the container
7. installs the admin SSH key (re-runs the `admin-ssh` unit) and **stops if no key
   was installed**. NixOS's own "nobody can log in" check is off because the key
   isn't in Nix, so this is what replaces it
8. joins the tailnet with a freshly minted single-use key (see [Tailnet join](#tailnet-join))

Every host gets at least the shared `admin-ssh` item (your SSH public key), so
every deploy asks for the token once.
If the rebuild fails, the container is left running for inspection, and nixlxc
prints the `pct enter` / `pct destroy` commands. A failed tailnet join only warns,
because the container works without it. Fix it later with **Tailnet join**.

### Tailnet join

Headscale pre-auth keys are single-use and short-lived, and any stored key would
have expired by the next deploy. So **no Tailscale key is stored anywhere**: not in
Proton Pass, not in the repo. At join time nixlxc:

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
running), nixlxc asks for the Headscale URL. It then prints the exact
`headscale preauthkeys create …` command to run and asks for the key at a hidden
prompt. Press Enter at either prompt to skip.

Re-join, or reprovision, at any time (menu: **Tailnet join**, which shows each
container's tailnet state):

```sh
nixlxc join music            # joins only if not already on the tailnet
nixlxc join --force music    # log out and re-register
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

1. `nixlxc deploy headscale`. Its own tailnet join may fail, because
   Headscale isn't reachable through Pangolin yet. That's expected and only warns.
2. In Pangolin, on the site Newt connected as, add an **HTTP resource** for your
   Headscale domain, targeting `127.0.0.1:8080`, with **SSO / authentication off**
   (Tailscale clients can't do browser SSO). Check that the Headscale URL now answers.
   (This is done in the UI on purpose: declaring it in Nix would put the domain in the repo.)
3. `nixlxc join headscale` (joins Headscale's own Tailscale client).
4. Deploy `immich` and `music`. They join automatically with keys minted on `headscale`.

### Moving a container to another node

Use Proxmox's own migration. Nothing in this repo needs re-running:

```sh
pct migrate <vmid> <target-node> --restart     # or Migrate in the UI
```

- **Restart migration, not live:** containers can't be live-migrated, so expect
  a short stop and start. The root disk is copied if it's on local storage.
- **NAS mounts:** they're marked `shared=1`, which tells Proxmox the path exists
  on every node, so it allows the migration. `nixlxc nas` makes that true by
  mounting every NAS dataset on every node.
- **Travels with the container:** the Tailscale identity, `/var/lib/secrets`, the
  MAC address (so a DHCP reservation still matches), and the uid mapping (the same
  on every node). The container stays on the tailnet under the same name.
- **nixlxc follows it:** `status` and `deploy` show it as deployed on its new node
  and won't deploy it again, and `rotate` / `join` find it wherever it is. They
  reach other nodes through the entry node's SSH connection.
- **The target node needs:** the same bridge (`vmbr0`, or `BRIDGE` in `container.conf`)
  and `/dev/net/tun`. Both are standard.
- **HA** (automatic restart on another node after a failure) additionally needs
  the root disk on shared storage (e.g. Ceph). With `local-lvm`, migrate by hand.

## 3. Rotating a secret

1. Update the value: **Secrets** > the host > *Check and fix* > *Change chosen
   fields* (or `nixlxc secrets update <host> [service]`, or edit it in the
   Proton Pass app). Audit again afterwards.
2. **Rotate secrets** > the host (or `nixlxc rotate <host>`).

This re-renders **all** of that host's templates, pushes them in, restarts the
units that read them (systemd only reads an `EnvironmentFile` when a unit starts),
and checks the admin SSH key is still installed. Service-to-unit mapping is
`unitsForService` in `cli/ops.go` (`<service>` restarts `<service>.service`).
Tailscale keys aren't rotated: they're minted per join.

## 4. Checklists

### Adding a new host

- [ ] `hosts/<name>/default.nix` with the service config. Pin its primary package
      with a new `nixpkgs-<name>` input in `flake.nix` and `site.pinnedPkgs` in `modules/base.nix`.
- [ ] Add `<name> = { };` to `hosts` in `flake.nix`.
- [ ] Open service ports only on `tailscale0`: `networking.firewall.interfaces.tailscale0.allowedTCPPorts`.
- [ ] `hosts/<name>/container.conf` with sizing (keys and defaults: `confDefaults` in `cli/repo.go`).
- [ ] If it keeps data on the NAS:
  - [ ] `MP0=/mnt/nas/<app>,mp=<path>,shared=1` (add `ro=1` if it only reads)
  - [ ] pin the service's uid/gid in `default.nix` (next free: 2003)
  - [ ] `site.nas.<app> = { path = ...; units = [ ... ]; };` (the marker guard)
  - [ ] on TrueNAS: child dataset under `data`, owner `100000+uid`, NFS share, `touch .nas`
  - [ ] `nixlxc nas` after pushing (mounts it on every node)
- [ ] Tailscale needs nothing: the deploy mints a single-use key and joins automatically.
- [ ] If the service has secrets: `secrets/<name>/<service>.env.tmpl` (with
      `# What:` / `# Get it:` help per value), then **Secrets** > `<name>` to fill
      and audit. Update SECRETS.md.
- [ ] `nix flake check` (it also parses every `container.conf` and template).
      Commit and push. Then **Deploy**.

### Adding a secret to a service

- [ ] Point the module at `"${config.site.secretsDir}/<service>.env"`. Use its
      `environmentFile` / `*File` option if it has one, otherwise
      `systemd.services.<unit>.serviceConfig.EnvironmentFile`.
- [ ] If the app needs the secret inside a config file: keep a `${VAR}` template
      in the repo and render it with `envsubst` in `ExecStartPre` into a 0700
      `RuntimeDirectory` (as a script file: systemd expands `$VARS` in `Exec*=` lines).
      If the app reads settings from env vars (Headscale does), the env file alone is enough.
- [ ] `secrets/<host>/<service>.env.tmpl`, with the help lines the guided prompts show:

      # What: what the value is (no domains or names: the repo is public)
      # Get it: where to find it, or how to make it
      # gen: base64-32          (only if 32 random bytes are a valid value)
      VAR={{ pass://PassCLI/<host>-<service>/VAR }}

- [ ] If the unit isn't `<service>.service`, add it to `unitsForService` in `cli/ops.go`.
- [ ] **Secrets** > `<host>`: the audit reports the new field as missing.
      *Fill in what's missing*. Add a row to SECRETS.md.
- [ ] Never: a value in the repo, a Nix string, `builtins.readFile`, or an option that takes the value itself.
