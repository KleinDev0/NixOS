# shellcheck shell=bash
# Shared helpers for deploy-lxc.sh and rotate-secrets.sh.
# Runs on the Proxmox host (Debian, bash, root), from a checkout of this repo.
# Sourced, not executed.

set -Eeuo pipefail
umask 077

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck disable=SC2034 # used by deploy-lxc.sh
GITHUB_REPO="KleinDev0/NixOS"
SECRETS_DIR_IN_CT="/var/lib/secrets"
NIXOS_BIN="/run/current-system/sw/bin"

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

require_root() { [[ $EUID -eq 0 ]] || die "run as root on the Proxmox host"; }

require_cmds() {
  local c
  for c in "$@"; do
    command -v "$c" >/dev/null 2>&1 || die "required command not found: $c"
  done
}

# validate_host <hostname>: must be a deployable host defined in this repo.
validate_host() {
  local host=$1
  [[ $host =~ ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ ]] || die "invalid hostname: '$host'"
  [[ $host != lxc-template ]] || die "lxc-template is the base image, not a deployable host"
  [[ -f "$REPO_ROOT/hosts/$host/default.nix" ]] \
    || die "no host '$host' (expected hosts/$host/default.nix)"
}

# load_conf <hostname>: read KEY=VALUE lines from hosts/<host>/container.conf
# into CONF. The file is parsed, never sourced, and unknown keys are an error.
load_conf() {
  local file="$REPO_ROOT/hosts/$1/container.conf" line key value
  [[ -f $file ]] || { log "no $file, using defaults"; return 0; }
  while IFS= read -r line || [[ -n $line ]]; do
    [[ $line =~ ^[[:space:]]*(#|$) ]] && continue
    [[ $line =~ ^([A-Z0-9_]+)=(.*)$ ]] || die "$file: bad line: $line"
    key=${BASH_REMATCH[1]} value=${BASH_REMATCH[2]}
    [[ -v CONF[$key] ]] || die "$file: unknown key: $key"
    CONF[$key]=$value
  done <"$file"
}

# find_vmid <hostname>: print the VMID of the container with that hostname
# (empty if none, error if more than one).
find_vmid() {
  local ids
  # pct list columns: VMID Status [Lock] Name, so Name is the last field.
  ids=$(pct list | awk -v h="$1" 'NR > 1 && $NF == h { print $1 }')
  [[ $(grep -c . <<<"$ids") -le 1 ]] || die "more than one container named '$1': $ids"
  printf '%s' "$ids"
}

# ct_exec <vmid> <command string>: run a command inside a NixOS container.
# pct exec does not get a NixOS PATH, so use a login shell by full path.
ct_exec() {
  local vmid=$1; shift
  pct exec "$vmid" -- "$NIXOS_BIN/bash" -lc "$1"
}

# ---------------------------------------------------------------------------
# Proton Pass session and secret rendering
# ---------------------------------------------------------------------------
PASS_SESSION_DIR=""
RENDER_DIR=""
JOIN_DIR=""
RENDERED=() # service names rendered into $RENDER_DIR/<service>.env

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

# pass_login [prompt]: prompt for the access token (hidden) and start a
# pass-cli session stored only in /dev/shm. The token is never an argument or a file.
pass_login() {
  local prompt=${1:-"Proton Pass access token (viewer)"}
  [[ -t 0 ]] || die "needs an interactive terminal for the token prompt"
  PASS_SESSION_DIR=$(mktemp -d /dev/shm/pass-session.XXXXXXXX)
  RENDER_DIR=$(mktemp -d /dev/shm/pass-render.XXXXXXXX)
  export PROTON_PASS_KEY_PROVIDER=fs
  export PROTON_PASS_SESSION_DIR=$PASS_SESSION_DIR

  local token
  read -rsp "$prompt: " token
  printf '\n' >&2
  [[ -n $token ]] || die "empty token"
  export PROTON_PASS_PERSONAL_ACCESS_TOKEN=$token
  unset token

  log "logging in to Proton Pass"
  pass-cli login >/dev/null || die "pass-cli login failed (bad or expired token?)"
  # The session exists now, so the token isn't needed by anything else.
  unset PROTON_PASS_PERSONAL_ACCESS_TOKEN
  pass-cli info >/dev/null 2>&1 || die "pass-cli session check (pass-cli info) failed"
}

# render_secrets <hostname>: render every secrets/<host>/*.env.tmpl into
# $RENDER_DIR, then check that every reference actually resolved.
render_secrets() {
  local host=$1 tmpl svc out line
  local dir="$REPO_ROOT/secrets/$host"
  shopt -s nullglob
  local templates=("$dir"/*.env.tmpl)
  shopt -u nullglob
  if [[ ${#templates[@]} -eq 0 ]]; then
    log "no secret templates for $host"
    return 0
  fi

  for tmpl in "${templates[@]}"; do
    svc=$(basename "$tmpl" .env.tmpl)
    out="$RENDER_DIR/$svc.env"
    log "rendering secrets/$host/$svc.env.tmpl"
    pass-cli inject --in-file "$tmpl" --out-file "$out" --force --file-mode 0600 >/dev/null \
      || die "pass-cli inject failed for $svc"
    # inject's exit code on unresolved references is undocumented, so verify.
    [[ -s $out ]] || die "$svc: rendered file is empty or missing"
    if grep -qE '\{\{|pass://' "$out"; then
      die "$svc: unresolved reference left in output (check item/field names)"
    fi
    while IFS= read -r line || [[ -n $line ]]; do
      [[ $line =~ ^[[:space:]]*(#|$) ]] && continue
      [[ $line =~ ^[A-Za-z_][A-Za-z0-9_]*=.+$ ]] \
        || die "$svc: line for '${line%%=*}' is malformed or has an empty value"
    done <"$out"
    RENDERED+=("$svc")
  done
}

# push_secrets <vmid>: copy rendered files into the container as root, 0600.
push_secrets() {
  local vmid=$1 svc
  [[ ${#RENDERED[@]} -gt 0 ]] || return 0
  # pct push needs the target directory to exist.
  ct_exec "$vmid" "install -d -m 0700 -o root -g root $SECRETS_DIR_IN_CT"
  for svc in "${RENDERED[@]}"; do
    log "pushing $svc.env"
    pct push "$vmid" "$RENDER_DIR/$svc.env" "$SECRETS_DIR_IN_CT/$svc.env" \
      --perms 600 --user 0 --group 0
  done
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
# (not in Proton Pass, not in the repo). When a container needs to join, a
# fresh key is minted on the Headscale container (same Proxmox host), pushed
# in, used once, and the file is deleted again whether or not the join worked.
HEADSCALE_CT="headscale"   # hostname of the Headscale container
TAILNET_TAGS="tag:services" # every server joins with this tag (tagged keys need no --user)
KEY_TTL="10m"              # pre-auth key lifetime. Single-use (never --reusable).
MINT_CMD="headscale preauthkeys create --tags $TAILNET_TAGS --expiration $KEY_TTL"

# ts_state <vmid>: print "<BackendState> <DNSName>" for the container's tailscaled.
ts_state() {
  ct_exec "$1" "tailscale status --json --peers=false" 2>/dev/null \
    | jq -r '"\(.BackendState // "Unknown") \(.Self.DNSName // "")"' 2>/dev/null \
    || echo "Unknown "
}

# mint_preauth_key: print a fresh single-use, tagged key, minted on the
# Headscale container. The key only ever travels through stdout into a shell
# variable, never through process arguments.
mint_preauth_key() {
  local hs json
  hs=$(find_vmid "$HEADSCALE_CT")
  [[ -n $hs ]] || { log "no '$HEADSCALE_CT' container on this Proxmox host"; return 1; }
  pct status "$hs" | grep -q 'status: running' || { log "'$HEADSCALE_CT' ($hs) is not running"; return 1; }
  json=$(ct_exec "$hs" "$MINT_CMD -o json") || { log "headscale preauthkeys create failed on $hs"; return 1; }
  jq -er '.key // empty' <<<"$json" || { log "no key in headscale's reply"; return 1; }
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
    echo "  (from the Proxmox host: pct exec <headscale-vmid> -- $NIXOS_BIN/bash -lc '$MINT_CMD')"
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
  local vmid=$1 force=${2:-} state key rc=0
  read -r state _ <<<"$(ts_state "$vmid")"
  if [[ $state == Running && -z $force ]]; then
    log "already on the tailnet ($(ts_state "$vmid" | cut -d' ' -f2-))"
    return 0
  fi

  log "minting a single-use pre-auth key ($TAILNET_TAGS, $KEY_TTL) on '$HEADSCALE_CT'"
  key=$(mint_preauth_key) || key=$(prompt_preauth_key) || return 1
  JOIN_DIR=$(mktemp -d /dev/shm/ts-join.XXXXXXXX)
  printf 'TAILSCALE_AUTH_KEY=%s\n' "$key" >"$JOIN_DIR/tailscale.env"
  unset key

  ct_exec "$vmid" "install -d -m 0700 -o root -g root $SECRETS_DIR_IN_CT"
  pct push "$vmid" "$JOIN_DIR/tailscale.env" "$SECRETS_DIR_IN_CT/tailscale.env" \
    --perms 600 --user 0 --group 0
  rm -rf -- "$JOIN_DIR"; JOIN_DIR=""

  if [[ -n $force ]]; then
    log "logging out of the tailnet first (--force)"
    ct_exec "$vmid" "tailscale logout" >/dev/null 2>&1 || true
  fi
  log "joining the tailnet"
  # tailscaled-autoconnect is Type=notify: the restart returns once the node
  # is Running, or fails after systemd's start timeout.
  ct_exec "$vmid" "systemctl restart tailscaled-autoconnect.service" || rc=$?

  # The key is spent (or useless) either way, so don't leave it lying around.
  ct_exec "$vmid" "rm -f $SECRETS_DIR_IN_CT/tailscale.env" || true

  read -r state _ <<<"$(ts_state "$vmid")"
  if [[ $rc -ne 0 || $state != Running ]]; then
    log "tailnet join failed (state: $state). See: pct exec $vmid -- $NIXOS_BIN/journalctl -u tailscaled-autoconnect"
    return 1
  fi
  log "joined the tailnet as $(ts_state "$vmid" | cut -d' ' -f2-)"
}
