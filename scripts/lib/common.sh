# shellcheck shell=bash
# Shared helpers for the scripts in scripts/.
# Runs on a Proxmox node (Debian, bash, root), from a checkout of this repo.
# Cluster-aware: containers are looked up across the whole cluster, and
# commands for a container run on whichever node currently holds it (over the
# cluster's own root SSH between nodes). Sourced, not executed.

set -Eeuo pipefail
umask 077

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck disable=SC2034 # used by deploy-lxc.sh
GITHUB_REPO="KleinDev0/NixOS"
SECRETS_DIR_IN_CT="/var/lib/secrets"
NIXOS_BIN="/run/current-system/sw/bin"
LOCAL_NODE="$(hostname -s)"

# NAS: TrueNAS dataset <pool>/data/<app>, mounted on every node at
# /mnt/nas/<app> by setup-nas.sh. Each dataset holds a marker file so a missing
# mount (an empty local folder) is never mistaken for the real data.
NAS_ROOT="/mnt/nas"
NAS_MARKER=".nas"

# Defaults for hosts/<name>/container.conf. Every supported key is listed here.
declare -A CONF=(
  [TEMPLATE]="local:vztmpl/nixos-lxc-template.tar.xz" # template volume (see docs/deploy.md)
  [STORAGE]="local-lvm"  # storage for the root disk
  [DISK]="16"            # root disk, GiB
  [CORES]="2"
  [MEMORY]="2048"        # MiB
  [SWAP]="512"           # MiB
  [BRIDGE]="vmbr0"
  [VLAN]=""              # VLAN tag, empty for none
  [HWADDR]=""            # fixed MAC (for a DHCP reservation), empty for random
  [ONBOOT]="1"
  [MP0]="" [MP1]="" [MP2]="" [MP3]="" # bind mounts, pct --mpN syntax
)

log() { printf '==> %s\n' "$*" >&2; }
die() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }

require_root() { [[ $EUID -eq 0 ]] || die "run as root on a Proxmox node"; }

require_cmds() {
  local c
  for c in "$@"; do
    command -v "$c" >/dev/null 2>&1 || die "required command not found: $c"
  done
}

# deployable_hosts: every host in the repo that can be deployed, sorted.
deployable_hosts() {
  local d
  for d in "$REPO_ROOT"/hosts/*/; do
    d=$(basename "$d")
    [[ $d != lxc-template && -f "$REPO_ROOT/hosts/$d/default.nix" ]] && echo "$d"
  done
  return 0
}

# validate_host <hostname>: must be a deployable host defined in this repo.
validate_host() {
  local host=$1
  [[ $host =~ ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ ]] || die "invalid hostname: '$host'"
  [[ $host != lxc-template ]] || die "lxc-template is the base image, not a deployable host"
  [[ -f "$REPO_ROOT/hosts/$host/default.nix" ]] \
    || die "no host '$host' (expected hosts/$host/default.nix)"
}

# load_conf <hostname>: reset CONF to defaults, then read KEY=VALUE lines from
# hosts/<host>/container.conf. Parsed, never sourced. Unknown keys are an error.
declare -A CONF_DEFAULTS=()
for _k in "${!CONF[@]}"; do CONF_DEFAULTS[$_k]=${CONF[$_k]}; done
unset _k
load_conf() {
  local file="$REPO_ROOT/hosts/$1/container.conf" line key value
  for key in "${!CONF_DEFAULTS[@]}"; do CONF[$key]=${CONF_DEFAULTS[$key]}; done
  [[ -f $file ]] || return 0
  while IFS= read -r line || [[ -n $line ]]; do
    [[ $line =~ ^[[:space:]]*(#|$) ]] && continue
    [[ $line =~ ^([A-Z0-9_]+)=(.*)$ ]] || die "$file: bad line: $line"
    key=${BASH_REMATCH[1]} value=${BASH_REMATCH[2]}
    [[ -v CONF[$key] ]] || die "$file: unknown key: $key"
    CONF[$key]=$value
  done <"$file"
}

# ---------------------------------------------------------------------------
# Cluster-wide container lookup and remote execution
# ---------------------------------------------------------------------------
declare -A CT_BY_NAME=() CT_NODE=() CT_STATUS=() CT_DUPES=()

# ct_index_refresh: (re)load every LXC in the cluster from pvesh.
ct_index_refresh() {
  local name vmid node status
  CT_BY_NAME=() CT_NODE=() CT_STATUS=() CT_DUPES=()
  while IFS=$'\t' read -r name vmid node status; do
    [[ -n $name ]] || continue
    if [[ -n ${CT_BY_NAME[$name]:-} ]]; then CT_DUPES[$name]="${CT_DUPES[$name]:-${CT_BY_NAME[$name]}} $vmid"; fi
    # shellcheck disable=SC2034 # CT_STATUS is read by deploy-lxc.sh
    CT_BY_NAME[$name]=$vmid CT_NODE[$vmid]=$node CT_STATUS[$vmid]=$status
  done < <(pvesh get /cluster/resources --type vm --output-format json \
    | jq -r '.[] | select(.type == "lxc") | [.name // "", (.vmid | tostring), .node, .status] | @tsv')
}

# find_vmid <hostname>: VMID of the container with that name anywhere in the
# cluster (empty if none, error if more than one).
find_vmid() {
  [[ ${#CT_NODE[@]} -gt 0 ]] || ct_index_refresh
  [[ -z ${CT_DUPES[$1]:-} ]] || die "more than one container named '$1' in the cluster: ${CT_DUPES[$1]}"
  printf '%s' "${CT_BY_NAME[$1]:-}"
}

# node_of <vmid>: the node that currently holds the container.
node_of() {
  [[ -n ${CT_NODE[$1]:-} ]] || ct_index_refresh
  [[ -n ${CT_NODE[$1]:-} ]] || die "container $1 not found in the cluster"
  printf '%s' "${CT_NODE[$1]}"
}

# on_node <node> <cmd...>: run a command on a cluster node (locally if it's this one).
on_node() {
  local node=$1; shift
  if [[ $node == "$LOCAL_NODE" ]]; then
    "$@"
  else
    ssh -o BatchMode=yes -o ConnectTimeout=10 "root@$node" -- "$(printf '%q ' "$@")"
  fi
}

# ct_exec <vmid> <command string>: run a command inside a NixOS container.
# pct exec does not get a NixOS PATH, so use a login shell by full path.
ct_exec() {
  on_node "$(node_of "$1")" pct exec "$1" -- "$NIXOS_BIN/bash" -lc "$2"
}

# ct_push <vmid> <local file> <path in container>: copy a file in as root, 0600.
# For a container on another node the content goes over SSH stdin (never in
# arguments) into /dev/shm there, and is removed straight after.
ct_push() {
  local vmid=$1 src=$2 dst=$3 node
  node=$(node_of "$vmid")
  if [[ $node == "$LOCAL_NODE" ]]; then
    pct push "$vmid" "$src" "$dst" --perms 600 --user 0 --group 0
  else
    # shellcheck disable=SC2016 # expanded by bash on the remote node, on purpose
    on_node "$node" bash -c 'umask 077; f=$(mktemp -p /dev/shm); trap "rm -f \"\$f\"" EXIT
      cat >"$f"; pct push "$1" "$f" "$2" --perms 600 --user 0 --group 0' _ "$vmid" "$dst" <"$src"
  fi
}

# ct_running <vmid>: true if the container is running right now.
ct_running() {
  on_node "$(node_of "$1")" pct status "$1" | grep -q 'status: running'
}

# ---------------------------------------------------------------------------
# NAS mounts
# ---------------------------------------------------------------------------
# nas_sources: the /mnt/nas/<app> sources in the current CONF's MP entries.
nas_sources() {
  local i src
  for i in 0 1 2 3; do
    src=${CONF[MP$i]%%,*}
    [[ $src == "$NAS_ROOT"/* ]] && echo "$src"
  done
  return 0
}

# check_nas_here <hostname>: the host's NAS mounts must be mounted on this node
# and contain the marker, so a container never starts on an empty local folder.
check_nas_here() {
  local src
  while read -r src; do
    [[ -n $src ]] || continue
    mountpoint -q "$src" || die "$1: $src is not mounted on $LOCAL_NODE. Run scripts/setup-nas.sh (see docs/deploy.md)"
    [[ -e "$src/$NAS_MARKER" ]] || die "$1: $src is mounted but has no $NAS_MARKER marker (or root can't see it). Check the NFS share's Mapall User/Group (docs/deploy.md), then create it on the NAS once if missing: touch <dataset>/$NAS_MARKER"
  done < <(nas_sources)
}

# ---------------------------------------------------------------------------
# Proton Pass session and secret rendering
# ---------------------------------------------------------------------------
PASS_SESSION_DIR=""
RENDER_DIR=""
JOIN_DIR=""
declare -A RENDERED=() # host -> space-separated services rendered into $RENDER_DIR/<host>/

cleanup() {
  local rc=$?
  set +e
  if [[ -n $PASS_SESSION_DIR && -d $PASS_SESSION_DIR ]]; then
    PROTON_PASS_SESSION_DIR=$PASS_SESSION_DIR pass-cli logout >/dev/null 2>&1 \
      || PROTON_PASS_SESSION_DIR=$PASS_SESSION_DIR pass-cli logout --force >/dev/null 2>&1
    rm -rf -- "$PASS_SESSION_DIR"
  fi
  [[ -n $RENDER_DIR ]] && rm -rf -- "$RENDER_DIR"
  [[ -n $JOIN_DIR ]] && rm -rf -- "$JOIN_DIR"
  unset PROTON_PASS_PERSONAL_ACCESS_TOKEN
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

PASS_VAULT="PassCLI" # vault the secret templates reference

# pass_token_help <viewer|editor>: how to get a token with that role, printed
# right before the token prompt. Commands from the pass-cli docs
# (protonpass.github.io/pass-cli: "pat create" and "pat access grant").
pass_token_help() {
  local role=$1 name expiry use
  if [[ $role == editor ]]; then
    name="secrets-editor" expiry="1h" use="writes vault items (set-secrets.sh --fix / --update)"
  else
    name="proxmox-deploy" expiry="3m" use="only reads secrets (deploy, rotate, audit)"
  fi
  cat >&2 <<HELP

  This needs a Proton Pass personal access token with the ${role^^} role on the
  '$PASS_VAULT' vault. It $use.

  Already have one? Paste it below (it starts with "pst_"). Tokens are shown only
  once at creation, so it's wherever you saved it. Not in the '$PASS_VAULT' vault itself.

  No token yet, or it expired? On your workstation (not here), logged in to
  pass-cli as yourself (pass-cli login):

    pass-cli pat create --name $name --expiration $expiry
    pass-cli pat access grant --personal-access-token-name $name \\
      --vault-name $PASS_VAULT --role $role

  Expiry options: 1h 1d 1w 1m 3m 6m 1y. To extend an existing token:
  pass-cli pat renew --help (the old token value stops working).

HELP
}

# pass_login [viewer|editor]: show how to get a token with that role, prompt
# for it (hidden), and start a pass-cli session stored only in /dev/shm. The
# token is never an argument or a file.
pass_login() {
  local role=${1:-viewer}
  [[ -t 0 ]] || die "needs an interactive terminal for the token prompt"
  PASS_SESSION_DIR=$(mktemp -d /dev/shm/pass-session.XXXXXXXX)
  RENDER_DIR=$(mktemp -d /dev/shm/pass-render.XXXXXXXX)
  export PROTON_PASS_KEY_PROVIDER=fs
  export PROTON_PASS_SESSION_DIR=$PASS_SESSION_DIR

  pass_token_help "$role"
  local token
  read -rsp "  Proton Pass access token, $role role (hidden): " token
  printf '\n' >&2
  [[ -n $token ]] || die "empty token"
  export PROTON_PASS_PERSONAL_ACCESS_TOKEN=$token
  unset token

  log "logging in to Proton Pass"
  pass-cli login >/dev/null || die "pass-cli login failed: wrong, expired or revoked token (see the instructions above)"
  # The session exists now, so the token isn't needed by anything else.
  unset PROTON_PASS_PERSONAL_ACCESS_TOKEN
  pass-cli info >/dev/null 2>&1 || die "pass-cli session check (pass-cli info) failed"
}

# host_templates <hostname>: the host's secret templates, one path per line:
# its own secrets/<host>/*.env.tmpl plus the shared secrets/common/*.env.tmpl
# (e.g. the admin SSH key, which every host gets). A host template wins over a
# common one with the same service name.
host_templates() {
  local f svc
  local -A seen=()
  shopt -s nullglob
  for f in "$REPO_ROOT/secrets/$1"/*.env.tmpl "$REPO_ROOT/secrets/common"/*.env.tmpl; do
    svc=$(basename "$f" .env.tmpl)
    [[ -z ${seen[$svc]:-} ]] || continue
    seen[$svc]=1
    echo "$f"
  done
  shopt -u nullglob
}

# host_has_secrets <hostname>: true if the host has any secret templates.
host_has_secrets() {
  [[ -n $(host_templates "$1") ]]
}

# render_secrets <hostname>: render every template from host_templates into
# $RENDER_DIR/<host>/, then check that every reference actually resolved.
render_secrets() {
  local host=$1 tmpl svc out line
  local -a templates done=()
  mapfile -t templates < <(host_templates "$host")
  RENDERED[$host]=""
  [[ ${#templates[@]} -gt 0 ]] || return 0
  mkdir -p "$RENDER_DIR/$host"

  for tmpl in "${templates[@]}"; do
    svc=$(basename "$tmpl" .env.tmpl)
    out="$RENDER_DIR/$host/$svc.env"
    log "$host: rendering ${tmpl#"$REPO_ROOT"/}"
    pass-cli inject --in-file "$tmpl" --out-file "$out" --force --file-mode 0600 >/dev/null \
      || die "$host: pass-cli inject failed for $svc"
    # inject's exit code on unresolved references is undocumented, so verify.
    [[ -s $out ]] || die "$host: $svc: rendered file is empty or missing"
    if grep -qE '\{\{|pass://' "$out"; then
      die "$host: $svc: unresolved reference left in output (check item/field names)"
    fi
    while IFS= read -r line || [[ -n $line ]]; do
      [[ $line =~ ^[[:space:]]*(#|$) ]] && continue
      [[ $line =~ ^[A-Za-z_][A-Za-z0-9_]*=.+$ ]] \
        || die "$host: $svc: line for '${line%%=*}' is malformed or has an empty value"
    done <"$out"
    done+=("$svc")
  done
  RENDERED[$host]="${done[*]}"
}

# push_secrets <hostname> <vmid>: copy the host's rendered files into the container.
push_secrets() {
  local host=$1 vmid=$2 svc
  [[ -n ${RENDERED[$host]:-} ]] || return 0
  # pct push needs the target directory to exist.
  ct_exec "$vmid" "install -d -m 0700 -o root -g root $SECRETS_DIR_IN_CT"
  for svc in ${RENDERED[$host]}; do
    log "$host: pushing $svc.env"
    ct_push "$vmid" "$RENDER_DIR/$host/$svc.env" "$SECRETS_DIR_IN_CT/$svc.env"
  done
}

# --- Admin SSH key -----------------------------------------------------------
# The key isn't in Nix, so NixOS's own "nobody can log in" build check is off
# (users.allowNoPasswordLogin in modules/base.nix). These two checks replace it:
# no deploy finishes without the key rendered, pushed and installed.
ADMIN_SSH_SVC="admin-ssh"                         # secrets/common/admin-ssh.env.tmpl
ADMIN_KEYS_DIR_IN_CT="/var/lib/ssh-authorized-keys" # see modules/ssh.nix

# require_admin_ssh_rendered <hostname>: die unless the admin key was rendered.
require_admin_ssh_rendered() {
  [[ " ${RENDERED[$1]:-} " == *" $ADMIN_SSH_SVC "* ]] \
    || die "$1: $ADMIN_SSH_SVC.env was not rendered (is secrets/common/$ADMIN_SSH_SVC.env.tmpl missing?). Without it every SSH login is refused"
}

# install_admin_ssh <vmid>: run the admin-ssh unit and check that a key landed.
# The restart is required: the template image has the identical unit, which
# was skipped at its first boot (no env file yet), and `nixos-rebuild switch`
# does not start a unit whose definition didn't change.
install_admin_ssh() {
  local vmid=$1
  ct_exec "$vmid" "systemctl restart $ADMIN_SSH_SVC.service" >/dev/null 2>&1 || true
  ct_exec "$vmid" "systemctl is-active --quiet $ADMIN_SSH_SVC.service \
    && find $ADMIN_KEYS_DIR_IN_CT -maxdepth 1 -type f -size +0 | grep -q ."
}

# units_for_service <service>: systemd units that read <service>.env.
units_for_service() {
  case $1 in
    *) echo "$1.service" ;;
  esac
}

# ---------------------------------------------------------------------------
# Tailnet join with a just-in-time Headscale pre-auth key
# ---------------------------------------------------------------------------
# Pre-auth keys are short-lived and single-use, so they are never stored
# (not in Proton Pass, not in the repo). When a container needs to join:
#   - a fresh key is minted on the Headscale container (any node in the cluster)
#   - the Headscale URL is read from that container's runtime env file, so the
#     domain never appears in the repo or in any other host's config
#   - the key is pushed as a file, used once via `tailscale up --auth-key=file:`,
#     and deleted whether or not the join worked
HEADSCALE_CT="headscale"    # hostname of the Headscale container
TAILNET_TAGS="tag:services" # every server joins with this tag (tagged keys need no --user)
KEY_TTL="10m"               # pre-auth key lifetime. Single-use (never --reusable).
MINT_CMD="headscale preauthkeys create --tags $TAILNET_TAGS --expiration $KEY_TTL"
KEY_FILE_IN_CT="$SECRETS_DIR_IN_CT/tailscale-authkey"

# ts_state <vmid>: print "<BackendState> <DNSName>" for the container's tailscaled.
ts_state() {
  ct_exec "$1" "tailscale status --json --peers=false" 2>/dev/null \
    | jq -r '"\(.BackendState // "Unknown") \(.Self.DNSName // "")"' 2>/dev/null \
    || echo "Unknown "
}

# headscale_vmid: VMID of the running Headscale container, or fail with a message.
headscale_vmid() {
  local hs
  hs=$(find_vmid "$HEADSCALE_CT")
  [[ -n $hs ]] || { log "no '$HEADSCALE_CT' container in the cluster"; return 1; }
  ct_running "$hs" || { log "'$HEADSCALE_CT' ($hs) is not running"; return 1; }
  printf '%s' "$hs"
}

# headscale_url: the Headscale URL from the Headscale container's runtime config.
headscale_url() {
  local hs url
  hs=$(headscale_vmid) || return 1
  url=$(ct_exec "$hs" "sed -n 's/^HEADSCALE_SERVER_URL=//p' $SECRETS_DIR_IN_CT/headscale.env" 2>/dev/null | head -n1)
  [[ -n $url ]] || { log "HEADSCALE_SERVER_URL not found in $SECRETS_DIR_IN_CT/headscale.env on '$HEADSCALE_CT'"; return 1; }
  printf '%s' "$url"
}

# mint_preauth_key: print a fresh single-use, tagged key, minted on the
# Headscale container. The key only ever travels through stdout into a shell
# variable, never through process arguments.
mint_preauth_key() {
  local hs json
  hs=$(headscale_vmid) || return 1
  json=$(ct_exec "$hs" "$MINT_CMD -o json") || { log "headscale preauthkeys create failed on $hs"; return 1; }
  jq -er '.key // empty' <<<"$json" || { log "no key in headscale's reply"; return 1; }
}

# prompt_login_url: fallback when the URL can't be read from the Headscale container.
prompt_login_url() {
  local url
  [[ -t 0 ]] || { log "no terminal to ask for the Headscale URL"; return 1; }
  read -rp "  Headscale URL (e.g. https://headscale.<your-domain>; Enter skips the join): " url
  [[ -n $url ]] || { log "no URL given, skipping the tailnet join"; return 1; }
  printf '%s' "$url"
}

# prompt_preauth_key: fallback when minting isn't possible. Shows the exact
# command to run on the Headscale host, then reads the key at a hidden prompt.
prompt_preauth_key() {
  local key
  [[ -t 0 ]] || { log "no terminal to ask for a key"; return 1; }
  {
    echo
    echo "  Create a key on the Headscale host, then paste it below:"
    echo
    echo "    sudo $MINT_CMD"
    echo
    echo "  (from a Proxmox node: pct exec <headscale-vmid> -- $NIXOS_BIN/bash -lc '$MINT_CMD')"
    echo "  Single-use and short-lived, so make it right before you paste. Enter skips the join."
  } >&2
  read -rsp "  Pre-auth key (hidden): " key; printf '\n' >&2
  [[ -n $key ]] || { log "no key given, skipping the tailnet join"; return 1; }
  printf '%s' "$key"
}

# join_tailnet <vmid> [force]: join the container to the tailnet if it isn't
# already. Returns non-zero (with a message) if it couldn't. Never fatal on
# its own: callers decide.
join_tailnet() {
  local vmid=$1 force=${2:-} state url key rc=0
  read -r state _ <<<"$(ts_state "$vmid")"
  if [[ $state == Running && -z $force ]]; then
    log "already on the tailnet ($(ts_state "$vmid" | cut -d' ' -f2-))"
    return 0
  fi

  url=$(headscale_url) || url=$(prompt_login_url) || return 1
  # The URL is placed in a shell command inside the container, so allow only URL characters.
  [[ $url =~ ^https?://[A-Za-z0-9.-]+(:[0-9]+)?/?$ ]] || { log "not a plain http(s) URL, refusing to use it"; return 1; }

  log "minting a single-use pre-auth key ($TAILNET_TAGS, $KEY_TTL) on '$HEADSCALE_CT'"
  key=$(mint_preauth_key) || key=$(prompt_preauth_key) || return 1
  JOIN_DIR=$(mktemp -d /dev/shm/ts-join.XXXXXXXX)
  printf '%s' "$key" >"$JOIN_DIR/authkey"
  unset key

  ct_exec "$vmid" "install -d -m 0700 -o root -g root $SECRETS_DIR_IN_CT"
  ct_push "$vmid" "$JOIN_DIR/authkey" "$KEY_FILE_IN_CT"
  rm -rf -- "$JOIN_DIR"; JOIN_DIR=""

  if [[ -n $force ]]; then
    log "logging out of the tailnet first (--force)"
    ct_exec "$vmid" "tailscale logout" >/dev/null 2>&1 || true
  fi
  log "joining the tailnet"
  # --auth-key=file: keeps the key out of process arguments. --reset avoids
  # "must mention all non-default flags" errors from earlier settings.
  ct_exec "$vmid" "tailscale up --reset --login-server='$url' --auth-key=file:$KEY_FILE_IN_CT --ssh --timeout=90s" || rc=$?

  # The key is spent (or useless) either way, so don't leave it lying around.
  ct_exec "$vmid" "rm -f $KEY_FILE_IN_CT" || true

  read -r state _ <<<"$(ts_state "$vmid")"
  if [[ $rc -ne 0 || $state != Running ]]; then
    log "tailnet join failed (state: $state). See: pct exec $vmid -- $NIXOS_BIN/journalctl -u tailscaled"
    return 1
  fi
  log "joined the tailnet as $(ts_state "$vmid" | cut -d' ' -f2-)"
}
