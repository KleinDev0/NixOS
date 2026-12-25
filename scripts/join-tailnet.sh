#!/usr/bin/env bash
# join-tailnet.sh [--force] <hostname>
#
# Join an existing container, on any node in the cluster, to the Headscale
# tailnet with a freshly minted, single-use, short-lived pre-auth key
# (tag:services, 10m). Use it when:
#   - deploy-lxc.sh warned that the join failed (e.g. Headscale wasn't reachable yet)
#   - a node was removed from Headscale, or its state was wiped
#   - --force: re-register a node that's already joined (logs out first)
#
# The key is minted on the Headscale container (wherever it runs) and the
# Headscale URL is read from that container's runtime config. The key is pushed
# into the target as /var/lib/secrets/tailscale-authkey, used once with
# `tailscale up --auth-key=file:`, and deleted whether or not the join worked.
# It is never stored in Proton Pass or the repo. If minting isn't possible, the
# script asks for the URL, prints the headscale command, and asks for the key at
# a hidden prompt. No Proton Pass token is needed.
# Run as root on a Proxmox node.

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
  require_cmds pct pvesh jq awk ssh
  validate_host "$host"

  vmid=$(find_vmid "$host")
  [[ -n $vmid ]] || die "no container named '$host' in the cluster"
  ct_running "$vmid" || die "container $vmid ($host) is not running"

  join_tailnet "$vmid" "$force" || die "$host did not join the tailnet"
}

main "$@"
