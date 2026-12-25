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
    tailscale) echo "tailscaled-autoconnect.service" ;;
    *) echo "$1.service" ;;
  esac
}
