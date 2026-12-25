#!/usr/bin/env bash
# join-tailnet.sh [--force] <hostname>
#
# Join an existing container to the Headscale tailnet with a freshly minted,
# single-use, short-lived pre-auth key (tag:services, 10m). Use it when:
#   - deploy-lxc.sh warned that the join failed (e.g. Headscale wasn't reachable yet)
#   - a node was removed from Headscale, or its state was wiped
#   - --force: re-register a node that's already joined (logs out first)
#
# The key is minted on the Headscale container on this Proxmox host, pushed
# into the target as /var/lib/secrets/tailscale.env, used once, and deleted
# whether or not the join worked. It is never stored in Proton Pass or the repo.
# If minting isn't possible, it prints the headscale command to run and asks
# for the key at a hidden prompt instead. No Proton Pass token is needed.
# Run as root on the Proxmox host.

# shellcheck source=lib/common.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/common.sh"

usage() { echo "usage: $0 [--force] <hostname>" >&2; exit 2; }

main() {
  local host="" force="" vmid
  while [[ $# -gt 0 ]]; do
    case $1 in
      --force) force=1 ;;
      -*) usage ;;
      *) [[ -z $host ]] || usage; host=$1 ;;
    esac
    shift
  done
  [[ -n $host ]] || usage
  require_root
  require_cmds pct jq awk
  validate_host "$host"

  vmid=$(find_vmid "$host")
  [[ -n $vmid ]] || die "no container named '$host'"
  pct status "$vmid" | grep -q 'status: running' || die "container $vmid ($host) is not running"

  join_tailnet "$vmid" "$force" || die "$host did not join the tailnet"
}

main "$@"
