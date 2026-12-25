#!/usr/bin/env bash
# deploy-lxc.sh <hostname>
#
# Create a NixOS LXC container on this Proxmox host, give it its secrets, and
# switch it to nixosConfigurations.<hostname> from this repo.
# Run as root from a checkout of the repo. See docs/deploy.md.
#
# Order matters: secrets are rendered BEFORE anything is created, so a bad
# token or a wrong reference stops the run with nothing half-made. The tailnet
# join comes last, with a single-use key minted on the spot (see
# join-tailnet.sh). A failed join only warns, because the container is fine without it.

# shellcheck source=lib/common.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/common.sh"

usage() { echo "usage: $0 <hostname>" >&2; exit 2; }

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

  log "creating container $vmid ($host)"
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
    if pct exec "$vmid" -- "$NIXOS_BIN/getent" hosts github.com >/dev/null 2>&1 \
      && pct exec "$vmid" -- "$NIXOS_BIN/getent" hosts cache.nixos.org >/dev/null 2>&1; then
      return 0
    fi
    sleep 3
  done
  die "no working DNS inside container $vmid after 3 minutes (check bridge/VLAN/DHCP)"
}

# flake_ref_for <hostname>: decide where the container builds its config from.
#   public repo  -> github:<owner>/<repo>/<commit>#<host> (the exact commit checked out here)
#   private repo -> path:/root/nixos-configs#<host>       (a tarball of this checkout)
# Sets REBUILD_MODE and FLAKE_REF.
REBUILD_MODE=""
FLAKE_REF=""
flake_ref_for() {
  local host=$1 rev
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
    FLAKE_REF="github:$GITHUB_REPO/$rev#$host"
  else
    REBUILD_MODE=local
    FLAKE_REF="path:/root/nixos-configs#$host"
  fi
  log "rebuild source: $REBUILD_MODE ($FLAKE_REF)"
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

main() {
  [[ $# -eq 1 ]] || usage
  local host=$1 vmid
  require_root
  require_cmds pct pvesh pvesm pass-cli git awk jq
  validate_host "$host"
  load_conf "$host"

  # Non-secret checks first, before asking for the token.
  [[ -z $(find_vmid "$host") ]] || die "a container named '$host' already exists (use rotate-secrets.sh, or destroy it first)"
  pvesm path "${CONF[TEMPLATE]}" >/dev/null 2>&1 || die "template not found: ${CONF[TEMPLATE]}"
  [[ -e /dev/net/tun ]] || die "/dev/net/tun missing on the host"
  flake_ref_for "$host"

  # 1. Secrets first: a bad token or reference fails here with nothing created.
  #    (Hosts without secret templates skip Proton Pass entirely.)
  if compgen -G "$REPO_ROOT/secrets/$host/*.env.tmpl" >/dev/null; then
    pass_login
    render_secrets "$host"
  else
    log "no secret templates for $host, so no Proton Pass login needed"
  fi

  # 2. Create and start the container.
  vmid=$(pvesh get /cluster/nextid)
  create_container "$vmid" "$host"
  log "starting $vmid"
  pct start "$vmid"
  wait_for_running "$vmid"
  wait_for_dns "$vmid"

  # 3. Secrets in place before any service starts for real.
  push_secrets "$vmid"

  # 4. Switch to the host's real configuration.
  [[ $REBUILD_MODE == local ]] && push_checkout "$vmid"
  log "nixos-rebuild switch --flake $FLAKE_REF (this can take a while)"
  if ! ct_exec "$vmid" "nixos-rebuild switch --flake '$FLAKE_REF'"; then
    die "rebuild failed. Container $vmid is left running so you can inspect it:
    pct enter $vmid      # look around (journalctl -xe)
    pct destroy $vmid --purge   # then re-run this script"
  fi

  # 5. Join the tailnet with a freshly minted single-use key. This comes after
  #    the rebuild on purpose: a failed join must never fail the deploy.
  if ! join_tailnet "$vmid"; then
    log "WARNING: $host is deployed but NOT on the tailnet yet. When Headscale is reachable, run:"
    log "    ./scripts/join-tailnet.sh $host"
  fi

  log "done: $host is container $vmid"
}

main "$@"
