# Deploying NixOS LXC containers on Proxmox

Everything runs from your **dev box** (any Linux machine with Nix and flakes),
with one tool, `nixlxc`:

```sh
git clone https://github.com/KleinDev0/NixOS.git nixos-configs
cd nixos-configs
nix develop          # nixlxc, pass-cli, ssh, git (nothing installed into the system)
nixlxc               # the dashboard
```

### The dashboard

`nixlxc` opens a full-screen dashboard. Each tab puts what the repo expects
next to what is really there, and marks every item: `✓` good, `!` needs
attention, `✗` missing or broken, `·` not checked. The tab bar carries a
summary of each tab, so the overall state is visible wherever you are.

| Tab | What you see | Keys |
|---|---|---|
| **1 Hosts** | every host: its container (ID, node, state), tailnet state, the NAS mounts it needs and whether the container has them, its secrets. The nodes, and whether the view was read over SSH or the API. | `space` select, `d` deploy, `u` update, `s` send secrets again, `j` join or re-join the tailnet, `e` change the tailnet name and where port 80 leads, `t` include in the tailnet or leave out |
| **2 Secrets** | every Proton Pass item and field the templates read: present, missing, placeholder, stored visibly, or not checked yet | `c` log in and check, `f` fill in the next missing one, `e` change the selected field, `l` log out |
| **3 NAS** | every data source: whether the NAS exports it, its state on each node (unit, mount, marker), and the containers that use it | `a` repair this one, `A` repair all, `e` change its export path |
| **4 Settings** | your local settings, with validation, and the optional Proxmox API token | `enter` edit, `s` save, `u` undo, `t` test the API connection, `h` token instructions |

Everywhere: `1`–`5` or `tab` switch tabs, `shift+↑` and `shift+↓` scroll whatever is
longer than its panel (the details, a plan, its output, the help), `r` reads everything again, `c` logs
in to a node that needs it, `p` shows the running plan (or the last result),
`?` shows all keys, `q` quits. `[` and `]` scroll too, for terminals that don't report
`shift` with an arrow, and so do Page Up and Page Down.

**Looking never changes anything.** Every change, to Proton Pass, to a node or
to a container, is first shown as a **plan**: what will happen, step by step,
per node, host or item, with anything that can't be undone marked
`DESTRUCTIVE`. Nothing happens until you press `y`. (One exception: a secret
value you type is saved as soon as you confirm it.) A plan that can't work yet
has no accept key; it says what to fix first. While a plan runs you see its
stages tick off and the live output of long commands (the NixOS rebuild), and
`ctrl+c` stops it after asking.

**Whenever nixlxc asks for a credential, it says how to get it** and the least
it needs: the Proton Pass login box says what happens next (and, for a token, the
exact `pass-cli` commands and role), a secret field shows what the value is and where it comes from, the
Proxmox API token has its own instructions (`h`), and before ssh asks for a
password you're told which node is asking and how to avoid the prompt.

Names you can pass `nixlxc` to open the dashboard on a tab: `nixlxc setup`
(Settings), `nixlxc secrets`, and `nixlxc deploy` / `rotate` / `join` without
a host (Hosts).

### Commands for scripts

The same operations work without the dashboard (`nixlxc help`). They print the
same plan and ask before changing anything:

```sh
nixlxc status                        # every host's container across the cluster
nixlxc deploy [--node N] <host...>
nixlxc secrets audit|fix|update <host|common|all> [service...]
nixlxc rotate <host>
nixlxc join [--force] <host>
nixlxc update <host>
nixlxc nas [--check]
nixlxc git                           # move this repo from GitHub to Gitea, and see who followed
nixlxc help api                      # how to create the read-only Proxmox API token
```

`nixlxc` drives Proxmox over **root SSH** using your normal `ssh` (one shared
connection per node for speed). The cluster view can optionally be read
through the **Proxmox API** with a read-only token instead (see below).
**Nothing is installed on Proxmox**: no Nix, no pass-cli, no jq.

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
- The dashboard never lets ssh ask out of the blue: a node that needs a login is
  shown as such, and ssh only gets the terminal when you press `c`. Adding your
  public key to root on one node removes the prompts altogether.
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

### Your local settings: the Settings tab

Things that identify your infrastructure (the entry node, the NAS address) are
**not in the repo** (it's public). They live in
`${XDG_CONFIG_HOME:-~/.config}/nixlxc/config` (mode 0600) on the dev box.
Edit them on the dashboard's **Settings** tab (`nixlxc setup` opens it, and a
first run starts there). Each setting explains itself beside the form, values
are validated before anything is saved, and `s` saves. The file is
`KEY=VALUE`, parsed, never sourced:

```sh
PVE_HOST=<entry node: host name, address or ~/.ssh/config alias>
NAS_SERVER=<NAS LAN address or local DNS name>     # optional; a bare host, no https://
NAS_EXPORT_BASE=/mnt/<pool>/data                   # the "data" parent dataset
NFS_OPTIONS=nfsvers=4,hard,noatime                 # default
NAS_PATH_NAVIDROME=/mnt/<pool>/media/music         # optional, per app (see NAS storage)
PVE_API_URL=https://<node>:8006                    # optional; this is the default
PVE_API_TOKEN_ID=nixlxc@pve!dashboard              # optional, with the secret (see below)
PVE_API_TOKEN_SECRET=<the token's secret>
PVE_API_FINGERPRINT=AA:BB:...                      # the node's certificate, pinned
```

### Reading the cluster through the Proxmox API (optional)

Without this, the Hosts tab needs a root SSH login to the entry node before it
can show anything, which means a password prompt on every start unless you use
an SSH key. With a **read-only API token**, the cluster view (nodes,
containers, their mount points) is read over HTTPS and loads straight away.

What the API is used for, and what it is not:

- **API (read-only token):** the Hosts tab and `nixlxc status`.
- **SSH (root), only when needed:** the NAS tab (mount state lives on each
  node, outside the API), each container's tailnet state, and every accepted
  plan. As far as we know an API token can't create a container with bind
  mounts or `/dev/net/tun` passthrough (Proxmox reserves those for root
  itself), and the API has no way to run a command in a container, push a file
  into one, or write a mount unit on a node.

**Create the token with the least it needs.** nixlxc reads four things:
`/cluster/resources`, `/nodes`, a container's config, and the token's own
permissions. Only the container list and configs need a privilege:
`VM.Audit` on `/vms` (see every guest's configuration, change nothing). So a
custom role with that single privilege is enough. The built-in `PVEAuditor`
role also works but additionally lets the token read node, cluster, storage,
SDN, pool and mapping configuration, none of which nixlxc needs.

On any node, as root:

```sh
pveum role add NixlxcRead --privs "VM.Audit"
pveum user add nixlxc@pve --comment "nixlxc read-only cluster view"
pveum acl modify /vms --users nixlxc@pve --roles NixlxcRead
pveum user token add nixlxc@pve dashboard --privsep 1 \
  --expire $(date -d '+1 year' +%s) --comment "nixlxc"
pveum acl modify /vms --tokens 'nixlxc@pve!dashboard' --roles NixlxcRead
pveum user token permissions nixlxc@pve dashboard    # shows: VM.Audit on /vms, nothing else
```

The role is granted twice on purpose: with privilege separation a token's
permissions are the intersection of its user's and its own, so both need it.
The user gets no password; it is only used through its token. `token add`
prints the token ID (`nixlxc@pve!dashboard`) and its secret **once**. The same
can be done in the web UI under Datacenter > Permissions (Roles, Users, API
Tokens, then two Permissions entries on `/vms`).

**Enter it in Settings**, under *Proxmox API*: the token ID and the secret
(typed hidden; nixlxc never shows it again). Then press `t` to test:

1. Proxmox nodes use a self-signed certificate by default, which your machine
   can't verify. The test shows the SHA-256 fingerprint the server presented.
   **The token has not been sent at this point.**
2. Compare it with the node's own: web UI > the node > System > Certificates
   (the Fingerprint column), or in the node's shell:

   ```sh
   f=/etc/pve/local/pveproxy-ssl.pem; [ -e "$f" ] || f=/etc/pve/local/pve-ssl.pem
   openssl x509 -in "$f" -noout -fingerprint -sha256
   ```

3. If they match, press `p` to pin it. nixlxc tests again, now sending the
   token, and tells you whether it was accepted and can read what it needs.
   Press `s` to save.

From then on nixlxc accepts exactly that certificate and never sends the token
anywhere else. If the certificate changes (renewed, or something is in
between), nixlxc says so loudly and reads nothing; it does **not** fall back
to SSH, and it won't re-pin with one key. Check the new fingerprint the same
way, then edit the field. To go back to SSH for the cluster view, remove the
token (`x`, then `s`).

The full instructions are always at hand: `h` on the API rows in Settings, or
`nixlxc help api`. To renew an expired token:
`pveum user token modify nixlxc@pve dashboard --expire $(date -d '+1 year' +%s) --regenerate 1`
prints a new secret.

The token secret sits in your settings file (0600), like the rest of your
settings. It can only read container configuration. It is never put in a
command line, an environment variable, a log or the repo.

### pass-cli

`nix develop` provides it (`proton-pass-cli` from the same stable nixpkgs). You
don't run it yourself: nixlxc does, in a session that lives only in a private
directory on tmpfs (`$XDG_RUNTIME_DIR` or `/dev/shm`).

**One login per run.** Each run of nixlxc asks for its own login, and no other run
uses it. It lasts until you close nixlxc, or press `l` on the Secrets tab. nixlxc
then logs out and deletes the session's files, also after Ctrl-C, a closed terminal
or an internal error. If it was killed or the computer crashed, the next start does
this in the background. A nixlxc that is still running is never touched.

A logout gets at most 10 seconds. If it fails, for example because you are offline,
the files are deleted all the same, but Proton may still list the session. nixlxc
tells you so when it closes. End it at account.proton.me, under **Settings > All
settings > Security and privacy > Session management**.

If you ever run `pass-cli login` yourself, that is a separate login. It stays on this
computer until you run `pass-cli logout`. nixlxc doesn't use it and doesn't end it,
but its login window tells you when there is one.

### Log in to Proton Pass

When nixlxc needs Proton Pass, press `enter` on the login box. `pass-cli login`
takes over the terminal and prints a link. Open it in your browser and log in; if
your account has an extra password, type it in the terminal when pass-cli asks
(nixlxc never sees it). The dashboard then comes back, logged in. That one login
checks, fills in and deploys. `ctrl+c` cancels only the login.

The vault is called `PassCLI`. Create it once in the Proton Pass app, or with
`pass-cli vault create --name PassCLI`.

**Access tokens, the narrower alternative.** The browser login can reach your
whole Proton Pass account while nixlxc runs. A token reaches only the vault you
grant it, and a viewer token can only read. Press `t` on the login box to use one
(in line mode, paste it at the login prompt). To create them, log in to pass-cli as
yourself, and log out again afterwards:

```sh
pass-cli login

# Read-only: enough to check secrets, deploy and rotate
pass-cli pat create --name proxmox-deploy --expiration 3m
pass-cli pat access grant --personal-access-token-name proxmox-deploy \
  --vault-name PassCLI --role viewer

# Read-write: also fills in and changes secrets. Short-lived; mint it when needed.
pass-cli pat create --name secrets-editor --expiration 1h
pass-cli pat access grant --personal-access-token-name secrets-editor \
  --vault-name PassCLI --role editor

# Without this, pass-cli stays logged in on this computer
pass-cli logout
```

Each token is shown **once**. Store the deploy token in a *different* vault (not
`PassCLI`), so the token can't read itself. Expiry is mandatory (`1h`…`1y`). Renew
with `pass-cli pat renew` (the old token stops working at once). nixlxc prints
these instructions where it asks for a token. The token is read at a hidden prompt
and handed only to `pass-cli login` through that one process's environment: never
a command-line argument, a file or a log.

### Fill and check the vault: Secrets

Open the **Secrets** tab (`2`, or `nixlxc secrets`). It lists every item and
field the templates expect, straight from the repo, and which hosts use each.
Until you log in, everything is marked "not checked". Press `c` to log in,
and every field gets its state:

```
✓ Proton Pass: logged in as editor
Checked 7 fields: ✓ 6 present   ✗ 1 missing   ! 0 need attention
  Item and field                State                    Used by
  admin-ssh                     ✓ its field is present   every host
     ADMIN_SSH_KEY              ✓ present
  headscale-newt                ✗ 1 of 3 fields missing  headscale
     PANGOLIN_ENDPOINT          ✓ present
     NEWT_ID                    ✓ present
     NEWT_SECRET                ✗ missing
```

| State | Meaning | Repair |
|---|---|---|
| ✗ the item does not exist | nothing with that title in the vault | `f` go to the next missing field and fill it in (`secrets fix`) |
| ✗ missing | the field has no value; checked one field at a time with `pass-cli inject`, exactly like a deploy | `f` |
| ! several items share this title | deploys would pick one at random | delete the extras in Proton Pass (the IDs are shown) |
| ! placeholder value | a value marked as not set yet (`none`); fine for a first deploy | `e` change it |
| ! not hidden | right name, but the value is visible in the app | `e`, then keep the value (`ctrl+k`): the item is stored again with hidden fields |
| ! not used by the template | a field on the item the template no longer reads | `e`: storing the item again drops it |

The field-type and stale-field checks read `pass-cli item view --output json`.
The docs don't describe that JSON (the shape is the one pass-cli 2.7.1 prints), so
these checks are best-effort, and the audit says "not checked" if it can't parse it. `nixlxc secrets audit` exits `0` when
everything is OK, `1` when it found issues.

`f` goes to the next missing field; `e` changes the selected one. If the current
login can only read, nixlxc asks for one that can write **before** you type anything.
**Each value is saved as soon as you confirm it**, and you are back at the table with
the field in its new state; press `f` again for the next. Proton Pass can take up to
20 seconds per value: press `esc` while it saves to go on with the next one. If
saving fails, what you typed is kept so you can try again. An item may be filled in one field at a time;
deploys that need it fail until it is complete. The entry box shows what it is and where to get it (the `# What:` / `# Get it:` lines of the
template). Values are typed hidden, twice; where the template allows it
(`# gen: base64-32`), `ctrl+g` makes 32 random bytes (base64). The CA's key (`# gen: certs-tab`)
has to match a certificate, so it can't be typed in: `e` goes to the Certs tab, which makes it,
and `f` and line mode skip it. No value is ever shown, in the dashboard or anywhere else.
In line mode (`nixlxc secrets fix|update`), the same prompts take `:gen` and
Enter.

How writes work:

- Items are **re-created**: the new item first, then the old one is permanently
  deleted. (Line mode asks before each item.) `pass-cli item update` only takes values as
  command-line arguments, which `ps` and endpoint monitoring can see. nixlxc never
  puts a value in a process argument (values go to pass-cli as JSON on stdin).
- Afterwards every field is read back with `pass-cli inject` and compared.

Then push changes into running containers: **Hosts** tab, select the host, `s` (or `nixlxc rotate <host>`).

### The base image

Every container starts from a small NixOS image (`.#lxc-template`) and switches to
its own config straight away. **There is nothing to do by hand:** when the node you
deploy on doesn't have the image yet, the plan says so, and nixlxc builds it on
the dev box, uploads it (about 270 MB) and checks that it arrived complete. Later
deploys on that node reuse it.

It is stored as `TEMPLATE=local:vztmpl/nixos-lxc-template.tar.xz`, on each node
separately (`local` storage isn't shared). To renew it, delete it in Proxmox
(`local` > CT Templates); the next deploy there uploads a fresh one.

> Your SSH public key isn't baked into the template (or any host). Every deploy
> installs it from the Proton Pass item `admin-ssh`.

### Where containers build from

A deploy always uses the repo as it is on your dev box, committed or not:

- **Clean and pushed:** the container builds straight from
  `github:KleinDev0/NixOS/<commit>#<host>`.
- **Anything else** (uncommitted changes, a commit that isn't on GitHub, a private
  repo): nixlxc copies a snapshot of the checkout into the container and builds
  from that. The snapshot holds the files git tracks, as they are on disk, so
  `git add` a new file first (Nix ignores it otherwise). It commits, stashes and
  pushes nothing. No GitHub credential ever goes into a container.

**Push it afterwards.** Every night each container rebuilds itself from the main branch, on
GitHub or on Gitea (`repo.json`), which undoes configuration that isn't there. The deploy
plan names the files that differ.

Once the repo is [on Gitea](#our-own-git-server-gitea), a deploy or update always copies the
checkout in. So nixlxc can repair every host, Gitea included, while Gitea is down.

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
| Headscale (nightly copies only) | `<pool>/data/headscale` | `/mnt/nas/headscale` | `/var/backup/headscale` (read-write) | `100000` / `100000` |
| Authentik (nightly dumps only) | `<pool>/data/authentik` | `/mnt/nas/authentik` | `/var/backup/authentik` (read-write) | `100071` / `100071` |
| Gitea (nightly copies only) | `<pool>/data/gitea` | `/mnt/nas/gitea` | `/var/backup/gitea` (read-write) | `102003` / `102003` |

Why 102001: the containers are unprivileged, so a uid N inside is uid 100000+N
outside. Immich runs as uid 2001 and Navidrome as 2002, pinned in Nix so they
never change. Headscale's copies are stored as the container's root (100000). Authentik's dumps
belong to PostgreSQL, which is uid 71 on every NixOS. Gitea runs as uid 2003.

**On TrueNAS, once per app:**

1. Create the child dataset under `data` (or wherever you keep it, see
   *Per-app export paths*) with the **Generic** preset (not SMB:
   that makes names case-insensitive and uses Windows-style permissions).
2. Set the dataset's owner to the same numeric IDs as in the table, mode `0700`
   for Immich, Headscale and Authentik. TrueNAS doesn't need users with those names. The Navidrome library
   only has to be readable (world-readable is fine).
3. Add an **NFS share** for that dataset:
   - **Mapall User** and **Mapall Group**: the IDs from the table. Required:
     see *Why Mapall* below.
   - **Hosts / Networks**: only your Proxmox nodes' addresses. With Mapall,
     anything allowed to mount the share gets the app's full access to it.
   - Navidrome: tick **Read Only** too (the container mount is read-only anyway).
You don't create anything else on the NAS by hand. Each dataset needs a marker
file, `.nas`, at its root: apps refuse to start without it, so an unmounted
(empty) folder on a node is never mistaken for your data. **nixlxc creates the
marker for you** when you apply the NAS plan (see below). It writes it through
the NFS mount on a Proxmox node, and only after checking that the path really
is an NFS mount of the export your settings name, so the marker can never end
up in a node's local folder.

If the share is **Read Only** (Navidrome's), the marker can't be written
through it. nixlxc says so; turn Read Only off on the share, apply again, then
turn it back on. That is needed once per dataset.

**Why Mapall.** NFS checks access by the uid the client sends, and two things
check the share as root, not as the app:

- `nixlxc deploy` and `nixlxc nas` look for `.nas` as root on the node. TrueNAS
  squashes root to `nobody` by default, which can't look inside a `0700` directory.
- systemd in the container checks `.nas` before starting the app (Immich's
  `AssertPathExists`). Container root reaches the NAS as uid 100000.

Both would fail with owner-only permissions, and Immich would refuse to start.
Mapall makes every request from the nodes count as the app's uid, so the checks
and the app all work, and anything written lands owned by the app.
(Not tested against TrueNAS yet: if creating the marker fails with
"permission denied", or a marker that exists isn't seen, check the Mapall
settings first.)

**On Proxmox, once for the whole cluster:** set the NAS address in the
**Settings** tab, then open the **NAS** tab. It shows every data source the
repo expects, on all three systems at once:

- **the NAS**: whether it lists the export (asked with `showmount -e` from the
  entry node; "unknown" if the NAS doesn't answer that),
- **each Proxmox node**: whether the mount unit is installed and current,
  whether the dataset is mounted, whether what is mounted is the export your
  settings name, and whether the marker is there,
- **each container that uses it**: whether the container has the mount point.

Looking changes nothing. Press `a` (the selected data source) or `A` (all of
them) to see the plan: per node, which mount units would be installed or
replaced, what would be mounted, and which markers would be created. Nothing
happens until you accept it. The same from a script:

```sh
nixlxc nas --check  # report only
nixlxc nas          # shows the plan, asks, then installs, mounts and creates markers
```

The list of datasets comes from the repo (every `/mnt/nas/<app>` in
`hosts/*/container.conf`). nixlxc writes one systemd `.mount` unit per dataset
(`Before=pve-guests.service`, `_netdev`, `WantedBy=remote-fs.target`) to every
online node over SSH, enables and starts it, and creates a missing marker.
Offline nodes are shown and skipped. Apply again after adding an app or a
node. It's safe to repeat: when everything is in place the plan is empty.

**Per-app export paths.** In **Settings**, below the NAS
address and base path, nixlxc lists every NAS app from the repo with the export
it will mount: the default (`<base>/<app>`) or a custom path. Edit an app's row
to give it its own path (for example a music library at
`/mnt/<pool>/media/music`), or press `d` to go back to the default; `e` on the
**NAS** tab does the same for the selected data source. It is saved in your
local settings only, as `NAS_PATH_<APP>=<path>` (the app name in capitals, e.g.
`NAS_PATH_NAVIDROME`), never in the repo. The NAS plan shows each app's source,
and a mount unit written for an older path is replaced and remounted. A
`NAS_PATH_` setting for an app no host uses is shown as unused; it is ignored
until you remove it (`d` on its row).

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

### Backups

- **Immich** dumps its database every night at 02:00 into `backups/` on its NAS dataset,
  next to the photos, and keeps 14 (its own built-in job; see *Administration > Settings*).
- **Headscale** is copied every night at 02:30: the database and the server's keys, as
  `headscale-<date>.tar.gz` on its NAS dataset, the newest 14. The live database stays
  on the container's disk, because SQLite can't be trusted on NFS. **The archives hold
  the server's private key**, so keep that dataset private. Run one now with
  `systemctl start headscale-backup` in the container.
- **Authentik**'s database is dumped every night at 02:30 as `authentik.sql.gz` on its NAS
  dataset; the one before it is kept as `authentik.prev.sql.gz`. **It holds the signing keys
  and password hashes**, so keep that dataset private. Run one now with
  `systemctl start postgresqlBackup-authentik` in the container.
- **Gitea** is copied every night at 02:30: repositories, database and settings, as
  `gitea-<date>.tar.gz` on its NAS dataset, the newest 14. **The archives hold its keys**, so
  keep that dataset private (mode `0700`). Every clone of this repo is a copy of it as well.
- **Navidrome**'s own database (users, playlists, play counts) is not copied anywhere.
- The containers themselves aren't backed up: a deploy rebuilds them.

**Restore Headscale, or bring in the files of another one.** In the container, as root,
with `db.sqlite` and `noise_private.key` (and `derp_server_private.key` if there is one)
from an archive or the old server. Stop the old server first, so its files are complete:

```sh
systemctl stop headscale
rm -f /var/lib/headscale/db.sqlite-wal /var/lib/headscale/db.sqlite-shm
install -m 0600 -o headscale -g headscale db.sqlite noise_private.key /var/lib/headscale/
systemctl start headscale
```

Devices only stay enrolled if the key comes along and the URL stays the same.

**Restore Authentik.** In the container, as root. This replaces its database:

```sh
systemctl stop authentik
sudo -u postgres dropdb authentik
gunzip -c /var/backup/authentik/authentik.sql.gz | sudo -u postgres psql -v ON_ERROR_STOP=1
systemctl start authentik
```

## 2. Deploying a container

```sh
cd nixos-configs && git pull
nix develop
nixlxc            # the Hosts tab
```

```
Nodes ✓ pve1 (entry)   ✓ pve2   ✗ pve3 offline                    read over SSH

  Host         Container       VMID  Node  Tailnet    NAS mounts  Secrets
  ✓ headscale  ✓ running       100   pve2  ✓ joined   · none      · not checked
› ! immich     ! not deployed              ·          · 1 needed  · not checked
  ! music      ! not deployed              ·          · 1 needed  · not checked
```

Move to a host that isn't deployed and press `d`, or mark several with `space`
first. Choose the node to create them on, read the plan, and press `y`.
From a script: `nixlxc deploy immich` deploys on the entry node, `--node <node>`
picks another.

nixlxc:

1. lists every host and its status across the cluster (`pvesh /cluster/resources`).
   Deployed hosts can't be selected. Named hosts that already exist are skipped,
   and two containers with the same name are an error.
2. decides the build source (see above) and checks, on the target node, the
   base image, the disk storage, the network bridge and (for hosts with our own
   certificates) the certificate network, and that each host's NAS mounts are mounted **with their `.nas`
   marker**, before asking for anything. Then it shows the plan and asks once.
3. logs in to pass-cli and renders every selected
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
8. joins the tailnet with the key from before step 4 (see [Tailnet join](#tailnet-join)),
   unless the host is left out of it

Every host gets at least the shared `admin-ssh` item (your SSH public key), so
every deploy asks for a login once.
If the rebuild fails, the container is left running for inspection, and nixlxc
prints the `pct enter` / `pct destroy` commands. A failed tailnet join only warns,
because the container works without it. Fix it later: **Hosts** tab, `j` (or `nixlxc join <host>`).

### Tailnet join

Headscale pre-auth keys are single-use and short-lived, and any stored key would
have expired by the next deploy. So **no Tailscale key is stored anywhere**: not in
Proton Pass, not in the repo.

**Every host joins unless you leave it out.** `t` on the Hosts tab switches it; it is
saved as `TAILNET=yes` or `TAILNET=no` in the host's `container.conf`. `headscale` is
left out because it runs the tailnet, and `authentik` because it is public. Reach them with `ssh admin@<its LAN
address>` or `pct enter`. The services of `immich` and `music` only listen on the
tailnet, so leaving those out makes them unreachable.

**The key comes first.** A deploy gets one key per host before it creates anything (or
right after headscale itself, when that is part of the same deploy) and keeps it in
memory. nixlxc also checks that your Headscale URL really leads to the `headscale`
container, by comparing the servers' public keys. If it leads to another Headscale, a
key made in the container would be refused (`invalid pre auth key`), so nixlxc says so
and asks you for a key from that server. Then it:

1. mints a key on the `headscale` container, on whichever node it runs:
   `headscale preauthkeys create --tags tag:services --expiration 2h`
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

If minting isn't possible (no `headscale` container in the cluster, it's not running,
or the URL leads to another server), nixlxc takes the Headscale URL from Proton Pass or
asks for it. It then shows the exact `headscale preauthkeys create …` command to run
and asks for the key at a hidden prompt. Press Enter at either prompt to skip.

Re-join, or reprovision, at any time (**Hosts** tab, `j`; the tab shows each
container's tailnet state):

```sh
nixlxc join music            # joins only if not already on the tailnet
nixlxc join --force music    # log out and re-register
```

The access policy has to know `tag:services` (`tagOwners`), which it does. See
[Who can reach what](#who-can-reach-what-the-access-policy).

**Networking:** with `--ostype unmanaged`, Proxmox doesn't configure networking
inside the container, so NixOS runs DHCP on `eth0` (`modules/lxc.nix`). For a
stable address, set `HWADDR` in `container.conf` and add a DHCP reservation.

**Bind mounts** (`MP0=` in `container.conf`): see [NAS storage](#nas-storage-truenas).
NAS mounts always carry `shared=1` so the container can be migrated.

### Who can reach what: the access policy

`hosts/headscale/policy.nix` says who may open what on the tailnet. **Anything not
listed there is blocked.**

| From | To | Ports |
|---|---|---|
| everyone's own devices | the servers (`tag:services`) | 80, 443 and the apps' own ports |
| the admin's devices (`group:admins`) | the servers | also 22 (OpenSSH) |
| everyone's own devices | their own other devices | all |

Servers can't open connections to each other or to anyone's devices. Nobody reaches
another person's devices.

**The app ports aren't in the file.** They are the ports each host opens on `tailscale0`
in its own config. Headscale only learns about a new one when it is updated itself, so
after you add or change a port, update that host and `headscale`.

**The admin** is the Headscale user `klein`. Without a login provider
(`HEADSCALE_OIDC_ISSUER` is `none`), the unit `headscale-admin-user` creates it if it is
missing. With one, the unit creates nothing: `klein` then comes from
[logging in with Authentik](#logging-in-with-authentik). It never changes or removes a user.
A device counts as the admin's only if it joined as that user: check with `headscale nodes list`.

**To change the policy:**

1. Edit `policy.nix`. A rule (`grants`) has `src` (who), `dst` (to what) and `ip` (which
   ports, like `tcp:443`). Use tags, groups and ports only: the repo is public.
2. Run `nix flake check`. It starts Headscale with the new policy on made-up devices. A
   mistake in the policy, or a server that can reach something, fails the check. If you
   change who may do what on purpose, change `policy-check.nix` with it.
3. Commit, push, and press `u` on `headscale`.

Headscale restarts for a new policy, which takes a few seconds. Devices stay connected to
each other meanwhile and get the new rules when it is back. The rules are for new
connections: one that is already open can stay open until it is closed.

See the rules in use with `headscale policy get` in the container.

**If it locks you out.** `headscale` itself isn't on the tailnet, so the policy can't
block the way in: use `ssh admin@<its LAN address>`, the container's Console in Proxmox, or
`pct enter <VMID>` on its node. Then, as root:

```sh
nixos-rebuild switch --rollback    # the version before
journalctl -u headscale -n 50      # if Headscale doesn't start, this says why
```

Undo the change in the repo too, or the nightly upgrade brings it back.

**Never let two Headscale users be called `klein`.** At once nobody is an admin any more, and
the next time Headscale starts, it refuses to (`multiple users found`). The first login through
Authentik always makes a new user, even if there is already one with that name. So rename the
old `klein` before that login: step 8 of [Logging in with Authentik](#logging-in-with-authentik).

If it already happened and Headscale still runs, only rename the old one, by its number:
`headscale users list`, then `headscale users rename --identifier <ID> --new-name klein-old`.
If it doesn't start any more, rename it in the database, as root in the container:

```sh
systemctl stop headscale
nix shell nixpkgs#sqlite -c sqlite3 /var/lib/headscale/db.sqlite \
  "UPDATE users SET name = 'klein-old' WHERE name = 'klein' AND provider_identifier IS NULL"
systemctl start headscale
```

### Tailscale SSH stays off

The policy has no `ssh` section, so Tailscale SSH refuses everyone. With one, people on the
tailnet would get a shell without an SSH key, and `admin` has passwordless sudo.

**For now, SSH to a server's tailnet address doesn't work at all.** Every host runs with
`tailscale up --ssh`, and then Tailscale answers port 22 on the tailnet itself, so OpenSSH
never sees the connection. Use the server's LAN address. To get OpenSSH on the tailnet, turn
the `--ssh` flag off (`modules/tailscale.nix` and the join in `cli/tailnet.go`).

### First rollout order

1. `nixlxc deploy headscale`. It doesn't join the tailnet itself.
2. In Pangolin, on the site Newt connected as, add an **HTTP resource** for your
   Headscale domain, targeting `127.0.0.1:8080`, with **SSO / authentication off**
   (Tailscale clients can't do browser SSO). Check that the Headscale URL now answers.
   (This is done in the UI on purpose: declaring it in Nix would put the domain in the repo.)
3. Deploy `immich` and `music`. They join automatically with keys minted on `headscale`.

### Logging in with Authentik

New devices log in to the tailnet at Authentik, in the browser. Servers still join with
pre-auth keys. Your domains go into the dashboards and Proton Pass, never into the repo.

1. **Headscale's fields**: on the Secrets tab, set the three `HEADSCALE_OIDC_*` fields to
   `none` for now. Headscale then runs as before, and `rotate` keeps working. Always save this
   item with nixlxc from the updated checkout: an older one deletes the fields it doesn't know.
2. **Newt**: create a new site in Pangolin for this host. Fill in `authentik-newt` and
   `authentik-authentik` (`ctrl+g` generates both values of the second).
3. **NAS**: create the dataset (table above) and apply it on the NAS tab.
4. **Deploy** `authentik`. The first start takes a few minutes. Before it is public, open it
   through a tunnel: `ssh -L 9000:127.0.0.1:9000 admin@<its LAN address>`, then
   `http://localhost:9000`. Log in as `akadmin` with the bootstrap password.
5. **In Authentik**:
   - Make your own user and add it to `authentik Admins`. Its username has to be exactly
     `klein`: the access policy knows the admin by that name.
   - *Flows > default-authentication-flow*: set the MFA validation stage to force users to set
     one up. By default, users without one skip it.
   - Make a group named exactly `tailnet` and add your user. Only its members may join.
   - *Applications > Create with provider*: OAuth2, slug `headscale`, confidential, redirect URI
     (strict) `https://<headscale's domain>/oidc/callback`, a signing key, **no** encryption key.
     Under grant types, keep only *Authorization Code*: Headscale needs no other.
6. **In Pangolin**: publish Authentik's domain as an HTTP resource on the new site, targeting
   `127.0.0.1:9000`, with **SSO / authentication off**.
   Then log in there and add a passkey and a second way in to your user and to `akadmin`. Not
   earlier: a passkey only works on the address it was made on.
7. **Connect Headscale**, in this order:
   1. Run `nixlxc update headscale`. From then on the group is enforced, and the server no
      longer makes its own `klein` once a login provider is set.
   2. Set the three `HEADSCALE_OIDC_*` fields. The issuer is
      `https://<authentik's domain>/application/o/headscale/`, with the slash at the end.
   3. Run `nixlxc rotate headscale`.
8. **Rename the old `klein`** before anyone logs in. In the `headscale` container, as root:

   ```sh
   headscale users rename --name klein --new-name klein-old
   ```

   Until the next step is done, nobody is an admin on the tailnet.
9. **Log in with one spare device** as the Authentik user `klein`:
   `tailscale up --login-server=<Headscale URL>`. Then check in the container:

   ```sh
   headscale users list            # exactly one klein, next to klein-old
   systemctl restart headscale     # proves that it still starts
   systemctl is-active headscale   # "active"
   ```

   If there are two, see [Who can reach what](#who-can-reach-what-the-access-policy).
10. **Move your other devices**: log each one out (`tailscale logout`) and in again as in step 9.
    Until then they belong to `klein-old`: not an admin, and cut off from your devices that have
    already moved. If `headscale nodes list` still shows a device's old entry, remove it with
    `headscale nodes delete --identifier <ID>`.

**What to know.**

- Someone new who joins reaches the servers on port 80, 443 and the apps' own ports, and their
  own other devices. They don't reach SSH or other people's devices. See the
  [access policy](#who-can-reach-what-the-access-policy).
- An Authentik administrator can log in as anyone, so also as `klein`. Protect `akadmin` and your
  own user with MFA.
- Authentik itself isn't on the tailnet, so the access policy doesn't concern it. It is reached
  through Pangolin.
- Taking someone out of `tailnet` stops new logins only. Remove their devices in Headscale too.
- If Authentik is down, joined devices keep working. Headscale looks for it only when it
  starts, for two minutes. If it gave up (`journalctl -u headscale`), restart it.
- The container can't open connections to private addresses on the local network, except
  for DNS and DHCP. On the certificate network it reaches Gitea and the CA, nothing else.
- Authentik is pinned and public, so update it soon after a security release:
  `nix flake update nixpkgs-authentik`.

### Updating a running container

**Hosts** tab, `u` (or `nixlxc update <host>`): backs the container up, switches
it to the configuration in your checkout, committed or not, and adds mount points from
`container.conf` that it lacks (that takes a restart). If the Proxmox Console doesn't open a
shell yet, it sets that too (no restart). Data, secrets, size and network
are left alone. The container isn't stopped for it: NixOS restarts only the services
that changed.

The backup is a normal Proxmox one (`vzdump`, on the node's storage with the most room
that takes backups), because Proxmox can't snapshot a container with a folder of the
node mounted. The NAS folders aren't in it. nixlxc keeps its newest three per container
and never touches yours. If it fails, the update stops with nothing changed. To go back,
restore it in Proxmox, or run `nixos-rebuild switch --rollback` in the container.
 As with a deploy, push the change too, or the nightly upgrade undoes it.

### Ports, the tailnet name and port 80

The **Hosts** tab lists what listens in each running container: the port, the service,
and where it can be reached from. Tailscale lets tailnet traffic in ahead of the
container's firewall, so on the tailnet the [access policy](#who-can-reach-what-the-access-policy)
decides who reaches a port; the firewall decides about the local network.

`e` changes two settings in the host's `container.conf`:

- `TAILNET_NAME`: its name on the tailnet (default: the host name). Headscale renames
  the machine when it reports the new name; it doesn't have to join again. If another
  machine has the name, Headscale adds `-1`.
- `WEB_PORT`: the port that port 80 on the tailnet leads to, so `http://<name>` opens
  the service. A firewall redirect, for tailnet traffic only. The service has to listen
  on more than localhost.

Saving commits that one file, whatever else is staged, and pushes the branch if you say
so. nixlxc refuses to commit or push with an email address that isn't a GitHub no-reply
one, because the repo is public. The container shows **update waiting** until you press `u`.

### HTTPS with our own certificates: the Certs tab

`music` and `immich` get HTTPS from an internal certificate authority, `ca`. HTTP keeps
working beside it, so a device that doesn't accept our certificate loses nothing.

Open the **Certs** tab (`5`) and press `n` until nothing is left to do. Each step is a plan
you accept first:

1. **Create the certificate network**: a virtual network inside Proxmox (an SDN zone of
   type VXLAN) without a gateway. Every node reloads its network, so do this at home.
   nixlxc uses the API token if it may change SDN (`nixlxc help api`), root SSH otherwise.
2. **Make the root certificate**: the keys are made in memory and stored in Proton Pass.
   This needs the browser login. The public certificates are committed to `certs/`.
3. **Put it on GitHub** (or Gitea, once the repo is there): pushes `main`. Hosts and devices get the certificate from there.
4. **Set up the CA container**. Its system is built on your dev box first, so a build that
   fails leaves nothing behind.
5. **Use the domain on the tailnet**: sets Headscale's `HEADSCALE_DNS_BASE_DOMAIN`. Full
   tailnet names change; machines stay joined. Saving an item keeps only the fields the
   templates in your checkout have. If the item has others (from another branch, say), this
   step refuses and names them.
6. **Turn on HTTPS** for each service: an ordinary update of the container.

Below the steps are instructions per device. For a phone, the QR code is above them when
all of it fits; `enter` shows it on the whole screen, which works from 80 by 24.

**What connects to what.** `ca` is on the certificate network only: no tailnet, no
internet, no SSH, port 443 open. Reach it with `pct enter`. Services ask it for
certificates there, and it connects back to their port 443 to check the name. Both find
each other through `/etc/hosts`, so Headscale has no say in it. VXLAN is not encrypted
between nodes: it relies on your LAN being trusted.

**What renews itself.** Service certificates live 90 days and renew after about 60. If `ca`
is down, there are about 30 days to fix it. Nothing alerts you yet: the Certs tab
shows a certificate that ends within 14 days.

**What doesn't.**

- `ca` has no internet, so it can't upgrade itself. Update it on the Hosts tab (`u`) every
  month or so. nixlxc builds it on your dev box with the latest stable packages. If its
  certificate changed, the update sends the new key too and needs a Proton Pass login.
- The intermediate lasts 2 years. The tab says when it is due: press `i`, then do the
  steps that are open again. Devices need no change.
- The root lasts 10 years. A new one has to be installed on every device.

**Changing the domain.** Set `domain` in `certs/settings.json`, commit it, and go through the
steps again. The root is limited to its domain, so this makes a new root, and every
device needs that one. If the repo is on Gitea, also update every host on the Hosts tab: a host
with the old root doesn't trust Gitea any more and gets no changes. `nixlxc git` names those.

**Adding a service.** Give the host an address in `certs/settings.json` (under `addresses`; `clients` is for hosts that only have to
reach Gitea), set
`site.https.port` in its `default.nix`, push, and do its step on the Certs tab. The CA has to
know the service's name, so step 4 is open again too. The same goes for a service whose
tailnet name changes.

### Our own Git server: Gitea

`gitea` holds this repo instead of GitHub, so nobody outside can read how things are set up.
On the tailnet it is called `git`: `https://git.<domain>`, or `http://git` for a device that
doesn't accept our certificate.

**How a host gets the repo.** Before each nightly upgrade it copies `main` to its own disk:

1. over the tailnet, at the name (`git.<domain>`, from MagicDNS),
2. if that fails, over the certificate network, at Gitea's address in `certs/settings.json`,
3. if that fails too, it uses the copy from last time. It then still gets package updates.

Both ways are HTTPS and accept only our own CA's certificate for that name, so nothing else can
pose as Gitea. `headscale` and `authentik` aren't on the tailnet and always take the second way. So does every
other host as soon as the [access policy](#who-can-reach-what-the-access-policy) is in use,
because that keeps servers apart. Leave it like that.

The packages themselves (nixpkgs) still come from GitHub and cache.nixos.org. They are public.

**Who can do what.** Everything on the tailnet and the certificate network can read the repo
without a login: the hosts have no password for it. So secrets still don't belong in it. **Whoever
can write to `main` controls every server.** Only your account can: `klein`, with the password from
Proton Pass or your usual SSH key. Turn on two-factor login in Gitea under Settings > Security.

**Set it up:**

1. On TrueNAS: the dataset and NFS share for `gitea` (see [NAS storage](#nas-storage-truenas)).
   Then the **NAS** tab, `A`.
2. **Secrets** tab: fill in `GITEA_ADMIN_PASSWORD` (`ctrl+g` makes one).
3. **Certs** tab, `n`: updates the CA, which has to learn the new name, and then deploys `gitea`.
   This also makes the account, adds your SSH key and makes the empty repository.
4. **Hosts** tab, `u` on every other host. `headscale` and `authentik` get their card on the certificate network.
5. `nixlxc git`. It checks that every host reaches Gitea and that you can push to it. Then it
   pushes the repo there, makes it this checkout's `origin`, and pushes to GitHub one last time.
   That last push tells the hosts to go to Gitea from then on.
6. The next day, `nixlxc git` again. When it says that every host follows Gitea, make the
   GitHub repository private or delete it.

What was public on GitHub may have been copied by others. Moving doesn't undo that.

**Going back:** set `source` in `repo.json` to `github`, push to both, and update the hosts.

**If Gitea is lost:** remove its container, deploy it again, and push from any clone:
`git push origin main`. That is all the hosts need. Accounts, issues and other repositories are in
the archives on the NAS; Gitea's documentation describes how to restore a dump.

### Getting into a container without the tailnet

- **The Console button in Proxmox** opens a root shell in the container. That shell starts
  without NixOS's `PATH`, so even `ls` is "not found". Run this first:

  ```sh
  exec /run/current-system/sw/bin/bash -l
  ```

  If the screen stays blank, the container is from before nixlxc set this up. Update it
  (**Hosts** tab, `u`), or run `pct set <vmid> --cmode shell` on its node. The setting needs
  no restart.
- **SSH on the local network:** `ssh admin@<LAN address>`, with your usual key. Port 22 is
  open there. `lxc-info -n <vmid> -iH` on its node prints its addresses. This doesn't work
  for `ca`, which has no SSH.
- **From its node, as root:** `pct enter <vmid>`. If commands are "not found" there, the line
  above fixes that too.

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

1. Update the value: **Secrets** tab, select the field, `e`
   (or `nixlxc secrets update <host> [service]`, or edit it in the
   Proton Pass app). Audit again afterwards.
2. **Hosts** tab, select the host, `s` (or `nixlxc rotate <host>`).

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
- [ ] Give it an address in `certs/settings.json`: under `addresses` with HTTPS, otherwise under
      `clients`. Without one it can't get this repo from Gitea, and `nix flake check` says so.
- [ ] Open service ports only on `tailscale0`: `networking.firewall.interfaces.tailscale0.allowedTCPPorts`.
      The access policy lets everyone's devices in on these ports. Update `headscale` too, or they stay blocked.
- [ ] `hosts/<name>/container.conf` with sizing (keys and defaults: `confDefaults` in `cli/repo.go`).
- [ ] If it keeps data on the NAS:
  - [ ] `MP0=/mnt/nas/<app>,mp=<path>,shared=1` (add `ro=1` if it only reads)
  - [ ] pin the service's uid/gid in `default.nix` (next free: 2004)
  - [ ] `site.nas.<app> = { path = ...; units = [ ... ]; };` (the marker guard)
  - [ ] on TrueNAS: child dataset under `data`, owner `100000+uid`, NFS share
  - [ ] **NAS** tab > apply (or `nixlxc nas`) after pushing: mounts it on every node and creates the `.nas` marker
- [ ] Tailscale needs nothing: the deploy mints a single-use key and joins automatically. To keep the host off the tailnet, add `TAILNET=no`.
- [ ] If the service has secrets: `secrets/<name>/<service>.env.tmpl` (with
      `# What:` / `# Get it:` help per value), then the **Secrets** tab to fill
      and audit. Update SECRETS.md.
- [ ] `nix flake check` (it also parses every `container.conf` and template).
      Commit and push. Then deploy it from the **Hosts** tab (`d`).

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
      # gen: certs-tab          (only for a key the Certs tab makes)
      VAR={{ pass://PassCLI/<host>-<service>/VAR }}

- [ ] If the unit isn't `<service>.service`, add it to `unitsForService` in `cli/ops.go`.
- [ ] **Secrets** tab: the check reports the new field as missing.
      Press `f` to fill it in. Add a row to SECRETS.md.
- [ ] Never: a value in the repo, a Nix string, `builtins.readFile`, or an option that takes the value itself.
