#!/usr/bin/env bash
# deploy-lxc.sh [hostname...]
#
# Create NixOS LXC containers on this Proxmox node, give them their secrets,
# and switch each to nixosConfigurations.<hostname> from this repo.
#
#   ./scripts/deploy-lxc.sh             # menu: pick from the hosts not yet deployed
#   ./scripts/deploy-lxc.sh immich      # just that host
#
# Hosts that already exist ANYWHERE in the cluster (e.g. migrated to another
# node) are shown as deployed and never deployed again.
#
# Order matters: every selected host's secrets are rendered BEFORE anything is
# created (one Proton Pass token prompt), so a bad token or a wrong reference
# stops the run with nothing half-made. headscale goes first when selected. The
# tailnet join comes last per host, with a single-use key minted on the spot
# (see join-tailnet.sh). A failed join only warns.
# Run as root from a checkout of the repo. See docs/deploy.md.

# shellcheck source=lib/common.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/common.sh"

usage() { echo "usage: $0 [hostname...]   (no hostname: choose from a menu)" >&2; exit 2; }

# create_container <vmid> <hostname>: the only step that knows about
# `pct create`, so it can be swapped for OpenTofu later.
create_container() {
  local vmid=$1 host=$2 net i
  net="name=eth0,bridge=${CONF[BRIDGE]},ip=dhcp"
  [[ -n ${CONF[VLAN]} ]] && net+=",tag=${CONF[VLAN]}"
  [[ -n ${CONF[HWADDR]} ]] && net+=",hwaddr=${CONF[HWADDR]}"

  local args=(
    "$vmid" "${CONF[TEMPLATE]}"
    --hostname "$host"
    --description "NixOS: nixosConfigurations.$host (github.com/$GITHUB_REPO)"
    --ostype unmanaged
    --unprivileged 1
    --features nesting=1
    --cores "${CONF[CORES]}"
    --memory "${CONF[MEMORY]}"
    --swap "${CONF[SWAP]}"
    --rootfs "${CONF[STORAGE]}:${CONF[DISK]}"
    --net0 "$net"
    --onboot "${CONF[ONBOOT]}"
    --cmode console
    --dev0 /dev/net/tun # Tailscale
  )
  for i in 0 1 2 3; do
    [[ -n ${CONF[MP$i]} ]] && args+=(--"mp$i" "${CONF[MP$i]}")
  done

  log "$host: creating container $vmid on $LOCAL_NODE"
  pct create "${args[@]}"
}

wait_for_running() {
  local vmid=$1
  for _ in $(seq 1 30); do
    pct status "$vmid" | grep -q 'status: running' && return 0
    sleep 2
  done
  die "container $vmid did not reach 'running'"
}

wait_for_dns() {
  local vmid=$1
  log "waiting for network and DNS inside $vmid"
  for _ in $(seq 1 60); do
    if ct_exec "$vmid" "getent hosts github.com && getent hosts cache.nixos.org" >/dev/null 2>&1; then
      return 0
    fi
    sleep 3
  done
  die "no working DNS inside container $vmid after 3 minutes (check bridge/VLAN/DHCP)"
}

# rebuild_source: decide where containers build their config from.
#   public repo  -> github:<owner>/<repo>/<commit> (the exact commit checked out here)
#   private repo -> path:/root/nixos-configs       (a tarball of this checkout)
REBUILD_MODE=""
FLAKE_BASE=""
rebuild_source() {
  local rev
  rev=$(git -C "$REPO_ROOT" rev-parse HEAD)
  if [[ -n $(git -C "$REPO_ROOT" status --porcelain) ]]; then
    die "uncommitted changes in $REPO_ROOT. Commit them, or stash to deploy HEAD"
  fi
  # Anonymous probe: succeeds only if the repo is public. No credentials used.
  if GIT_TERMINAL_PROMPT=0 git -c credential.helper= ls-remote --exit-code \
      "https://github.com/$GITHUB_REPO.git" HEAD >/dev/null 2>&1; then
    git -C "$REPO_ROOT" fetch --quiet origin || die "git fetch failed"
    [[ -n $(git -C "$REPO_ROOT" branch -r --contains "$rev") ]] \
      || die "commit $rev is not on GitHub yet. Push it first"
    REBUILD_MODE=github
    FLAKE_BASE="github:$GITHUB_REPO/$rev"
  else
    REBUILD_MODE=local
    FLAKE_BASE="path:/root/nixos-configs"
  fi
  log "rebuild source: $REBUILD_MODE ($FLAKE_BASE)"
}

push_checkout() {
  local vmid=$1 tarball
  tarball=$(mktemp /tmp/nixos-configs.XXXXXXXX.tar)
  # Only tracked files from HEAD. No .git, no credentials.
  git -C "$REPO_ROOT" archive --format=tar -o "$tarball" HEAD
  pct push "$vmid" "$tarball" /root/nixos-configs.tar --perms 600
  rm -f -- "$tarball"
  ct_exec "$vmid" "rm -rf /root/nixos-configs && mkdir -p /root/nixos-configs \
    && tar -xf /root/nixos-configs.tar -C /root/nixos-configs && rm /root/nixos-configs.tar"
}

# status_of <hostname>: "deployed" line, or empty if not deployed anywhere.
status_of() {
  local vmid
  vmid=$(find_vmid "$1")
  [[ -n $vmid ]] && printf 'deployed: CT %s on %s (%s)' "$vmid" "${CT_NODE[$vmid]}" "${CT_STATUS[$vmid]}"
  return 0
}

# choose_hosts: interactive menu of every deployable host and its status
# across the cluster. Fills SELECTED with the chosen, not-yet-deployed hosts.
SELECTED=()
choose_hosts() {
  local -a hosts open=()
  local i st answer n
  mapfile -t hosts < <(deployable_hosts)
  [[ ${#hosts[@]} -gt 0 ]] || die "no hosts in $REPO_ROOT/hosts"
  [[ -t 0 ]] || die "no terminal for the menu. Pass hostnames as arguments instead"

  echo >&2
  echo "  Deployable hosts (status across the whole cluster):" >&2
  echo >&2
  for i in "${!hosts[@]}"; do
    st=$(status_of "${hosts[i]}")
    if [[ -n $st ]]; then
      printf '     %-3s %-14s %s\n' "-" "${hosts[i]}" "$st" >&2
    else
      open+=("${hosts[i]}")
      printf '     %-3s %-14s %s\n' "${#open[@]})" "${hosts[i]}" "not deployed" >&2
    fi
  done
  echo >&2
  [[ ${#open[@]} -gt 0 ]] || { log "everything is already deployed, nothing to do"; exit 0; }

  while true; do
    read -rp "  Deploy which? Numbers (e.g. 1 3), 'a' = all not deployed, Enter = cancel: " answer
    [[ -n $answer ]] || { log "cancelled"; exit 0; }
    SELECTED=()
    if [[ $answer =~ ^[Aa](ll)?$ ]]; then
      SELECTED=("${open[@]}")
      return 0
    fi
    for n in ${answer//,/ }; do
      if [[ $n =~ ^[0-9]+$ ]] && (( n >= 1 && n <= ${#open[@]} )); then
        [[ " ${SELECTED[*]} " == *" ${open[n-1]} "* ]] || SELECTED+=("${open[n-1]}")
      else
        echo "  '$n' isn't one of the numbers above" >&2; SELECTED=(); break
      fi
    done
    [[ ${#SELECTED[@]} -gt 0 ]] && return 0
  done
}

# preflight <hostname>: non-secret checks before anything is asked or created.
preflight() {
  local host=$1
  load_conf "$host"
  pvesm path "${CONF[TEMPLATE]}" >/dev/null 2>&1 || die "$host: template not found: ${CONF[TEMPLATE]}"
  check_nas_here "$host"
}

# deploy_one <hostname>: create, start, push secrets, rebuild, join.
deploy_one() {
  local host=$1 vmid existing
  load_conf "$host"
  # Check again right before creating: the menu's check may be minutes old
  # (earlier hosts in this run, or another session may have created it since).
  ct_index_refresh
  existing=$(find_vmid "$host")
  [[ -z $existing ]] || die "$host now exists as CT $existing on ${CT_NODE[$existing]}. Not creating a duplicate. Re-run to deploy the rest"
  vmid=$(pvesh get /cluster/nextid)
  create_container "$vmid" "$host"
  log "$host: starting $vmid"
  pct start "$vmid"
  ct_index_refresh
  wait_for_running "$vmid"
  wait_for_dns "$vmid"

  # Secrets in place before any service starts for real.
  push_secrets "$host" "$vmid"

  # Switch to the host's real configuration.
  [[ $REBUILD_MODE == local ]] && push_checkout "$vmid"
  log "$host: nixos-rebuild switch --flake $FLAKE_BASE#$host (this can take a while)"
  if ! ct_exec "$vmid" "nixos-rebuild switch --flake '$FLAKE_BASE#$host'"; then
    die "$host: rebuild failed. Container $vmid is left running so you can inspect it:
    pct enter $vmid             # look around (journalctl -xe)
    pct destroy $vmid --purge   # then deploy it again"
  fi

  # The admin SSH key replaces NixOS's lockout check, so a missing key is fatal.
  log "$host: installing the admin SSH key"
  if ! install_admin_ssh "$vmid"; then
    die "$host: the admin SSH key is NOT installed, so every SSH login would be refused.
    Container $vmid is left running (pct enter still works):
    pct enter $vmid; journalctl -u $ADMIN_SSH_SVC   # why (empty value, or not a public key?)
    ./scripts/set-secrets.sh --fix common        # correct ADMIN_SSH_KEY in Proton Pass
    ./scripts/rotate-secrets.sh $host && ./scripts/join-tailnet.sh $host"
  fi

  # Join the tailnet with a freshly minted single-use key. After the rebuild on
  # purpose: a failed join must never fail the deploy.
  if ! join_tailnet "$vmid"; then
    log "WARNING: $host is deployed but NOT on the tailnet yet. When Headscale is reachable, run:"
    log "    ./scripts/join-tailnet.sh $host"
  fi
  log "$host: done, container $vmid on $LOCAL_NODE"
}

main() {
  local host st need_token=0
  local -a wanted=() ordered=()
  require_root
  require_cmds pct pvesh pvesm pass-cli git awk jq ssh mountpoint
  [[ -e /dev/net/tun ]] || die "/dev/net/tun missing on this node"
  [[ ${1:-} != -* ]] || usage
  ct_index_refresh

  if [[ $# -eq 0 ]]; then
    choose_hosts
    wanted=("${SELECTED[@]}")
  else
    for host in "$@"; do
      validate_host "$host"
      st=$(status_of "$host")
      if [[ -n $st ]]; then log "$host is already $st, skipping"; else wanted+=("$host"); fi
    done
    [[ ${#wanted[@]} -gt 0 ]] || { log "nothing to deploy"; exit 0; }
  fi

  # headscale first: the others join the tailnet through it.
  for host in "${wanted[@]}"; do [[ $host == "$HEADSCALE_CT" ]] && ordered+=("$host"); done
  for host in "${wanted[@]}"; do [[ $host == "$HEADSCALE_CT" ]] || ordered+=("$host"); done

  # Non-secret checks for every host before asking for anything.
  rebuild_source
  for host in "${ordered[@]}"; do
    preflight "$host"
    host_has_secrets "$host" && need_token=1
  done

  echo >&2
  read -rp "  Deploy ${ordered[*]} on $LOCAL_NODE? [y/N] " st
  [[ $st =~ ^[Yy]([Ee][Ss])?$ ]] || { log "cancelled"; exit 0; }

  # Secrets for every host first: a bad token or reference stops here with
  # nothing created. Hosts without templates skip Proton Pass entirely.
  if [[ $need_token == 1 ]]; then
    pass_login viewer
    for host in "${ordered[@]}"; do
      render_secrets "$host"
      require_admin_ssh_rendered "$host"
    done
  else
    log "no secret templates for the selected hosts, so no Proton Pass login needed"
  fi

  for host in "${ordered[@]}"; do deploy_one "$host"; done
  log "all done: ${ordered[*]}"
}

main "$@"
