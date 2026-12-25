#!/usr/bin/env bash
# setup-nas.sh [--check]
#
# Mount the NAS datasets on EVERY node of the Proxmox cluster, so containers
# can bind them and still be migrated between nodes (their mount points are
# marked shared=1, which tells Proxmox the path exists on all nodes).
#
#   NAS dataset   <pool>/data/<app>  (one child dataset per app, under "data")
#   NFS export    <NAS_EXPORT_BASE>/<app>
#   on each node  /mnt/nas/<app>     (a systemd .mount unit, not fstab, and
#                                     not Proxmox storage, so nothing shows up
#                                     in the Proxmox storage menu)
#
# Which apps: every /mnt/nas/<app> used by an MPn= line in hosts/*/container.conf.
# Where the NAS is: /etc/nas.conf on the node you run this from. It's
# deliberately NOT in the repo (the repo is public). Example:
#
#   NAS_SERVER=<NAS LAN address or local DNS name>
#   NAS_EXPORT_BASE=/mnt/<pool>/data         # the "data" parent dataset
#   NFS_OPTIONS=nfsvers=4,hard,noatime       # optional
#
# Use the NAS's LAN address, not MagicDNS: Headscale runs in this cluster, so
# routing storage through the tailnet would make storage depend on Headscale.
#
# Safe to re-run: it rewrites the units and mounts anything not yet mounted.
# --check only reports. Run as root on any node.

# shellcheck source=lib/common.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/common.sh"

NAS_CONF="/etc/nas.conf"

usage() { echo "usage: $0 [--check]" >&2; exit 2; }

# nas_apps: unique app names from /mnt/nas/<app> mount sources across all hosts.
nas_apps() {
  local host src
  while read -r host; do
    load_conf "$host"
    while read -r src; do
      [[ -n $src ]] && basename "$src"
    done < <(nas_sources)
  done < <(deployable_hosts)
}

# read_nas_conf: parse /etc/nas.conf (KEY=VALUE, parsed, never sourced).
NAS_SERVER="" NAS_EXPORT_BASE="" NFS_OPTIONS="nfsvers=4,hard,noatime"
read_nas_conf() {
  local line key value
  [[ -f $NAS_CONF ]] || die "$NAS_CONF not found. Create it (see the top of this script or docs/deploy.md)"
  while IFS= read -r line || [[ -n $line ]]; do
    line=${line%%#*}; line=${line%"${line##*[![:space:]]}"}
    [[ -n $line ]] || continue
    [[ $line =~ ^(NAS_SERVER|NAS_EXPORT_BASE|NFS_OPTIONS)=(.+)$ ]] || die "$NAS_CONF: bad line: $line"
    key=${BASH_REMATCH[1]} value=${BASH_REMATCH[2]}
    printf -v "$key" '%s' "$value"
  done <"$NAS_CONF"
  [[ $NAS_SERVER =~ ^[A-Za-z0-9.:-]+$ ]] || die "$NAS_CONF: NAS_SERVER missing or not a host name/address"
  [[ $NAS_EXPORT_BASE =~ ^/[A-Za-z0-9._/-]+$ ]] || die "$NAS_CONF: NAS_EXPORT_BASE missing or not an absolute path"
  [[ $NFS_OPTIONS =~ ^[A-Za-z0-9=,._-]+$ ]] || die "$NAS_CONF: NFS_OPTIONS has unexpected characters"
}

# node_payload <check-only> <app...>: the bash script run on each node.
node_payload() {
  local check=$1; shift
  cat <<EOF
set -euo pipefail
check=$check
apps=($(printf '%q ' "$@"))
EOF
  cat <<'EOF'
units=()
if [[ $check == 0 ]]; then
  command -v mount.nfs >/dev/null || { echo "  mount.nfs missing on $(hostname -s): apt install nfs-common" >&2; exit 1; }
  install -d -m 0755 NAS_ROOT_PLACEHOLDER
  for app in "${apps[@]}"; do
    where="NAS_ROOT_PLACEHOLDER/$app"
    unit=$(systemd-escape -p --suffix=mount "$where")
    install -d -m 0755 "$where"
    cat >"/etc/systemd/system/$unit" <<UNIT
# Managed by nixos-configs scripts/setup-nas.sh. Re-run it instead of editing.
[Unit]
Description=NAS dataset $app
Wants=network-online.target
After=network-online.target
# Mount before Proxmox starts guests at boot. Ordering only: if the NAS is
# down, guests still start and the app refuses to run (marker missing).
Before=pve-guests.service

[Mount]
What=NAS_WHAT_PLACEHOLDER/$app
Where=$where
Type=nfs
Options=NAS_OPTS_PLACEHOLDER,_netdev
TimeoutSec=30

[Install]
WantedBy=remote-fs.target
UNIT
    units+=("$unit")
  done
  systemctl daemon-reload
  for unit in "${units[@]}"; do
    systemctl enable "$unit" >/dev/null 2>&1 || true
    systemctl start "$unit" 2>/dev/null || true
  done
fi
for app in "${apps[@]}"; do
  where="NAS_ROOT_PLACEHOLDER/$app"
  if mountpoint -q "$where"; then
    if [[ -e "$where/NAS_MARKER_PLACEHOLDER" ]]; then s="mounted, marker OK"
    else s="mounted, NO MARKER (touch $where/NAS_MARKER_PLACEHOLDER on the NAS)"; fi
  else
    s="NOT MOUNTED (journalctl -u $(systemd-escape -p --suffix=mount "$where"))"
  fi
  printf '    %-14s %s\n' "$app" "$s"
done
EOF
}

main() {
  local check=0 node payload
  local -a apps nodes
  case ${1:-} in
    "") ;;
    --check) check=1 ;;
    *) usage ;;
  esac
  require_root
  require_cmds pvesh jq ssh

  mapfile -t apps < <(nas_apps | sort -u)
  [[ ${#apps[@]} -gt 0 ]] || die "no host uses a $NAS_ROOT/<app> mount (MPn= in hosts/*/container.conf)"
  read_nas_conf

  payload=$(node_payload "$check" "${apps[@]}")
  payload=${payload//NAS_ROOT_PLACEHOLDER/$NAS_ROOT}
  payload=${payload//NAS_MARKER_PLACEHOLDER/$NAS_MARKER}
  payload=${payload//NAS_WHAT_PLACEHOLDER/$NAS_SERVER:$NAS_EXPORT_BASE}
  payload=${payload//NAS_OPTS_PLACEHOLDER/$NFS_OPTIONS}

  mapfile -t nodes < <(pvesh get /nodes --output-format json | jq -r '.[] | select(.status == "online") | .node' | sort)
  [[ ${#nodes[@]} -gt 0 ]] || die "no online nodes found"
  log "NAS datasets: ${apps[*]}"
  log "nodes: ${nodes[*]}$([[ $check == 1 ]] && echo '  (check only)')"
  for node in "${nodes[@]}"; do
    echo "  $node:" >&2
    on_node "$node" bash -s <<<"$payload" >&2 || log "WARNING: $node failed (see above)"
  done
  pvesh get /nodes --output-format json | jq -r '.[] | select(.status != "online") | .node' \
    | while read -r node; do log "WARNING: $node is offline. Re-run this when it's back"; done
}

main "$@"
