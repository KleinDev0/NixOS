#!/usr/bin/env bash
# rotate-secrets.sh <hostname>
#
# Re-render every secret for an existing container from Proton Pass, push the
# files in, and restart the services that read them. systemd only reads an
# EnvironmentFile when a unit starts, so the restart is what applies the change.
# Run as root on the Proxmox host from a checkout of this repo.

# shellcheck source=lib/common.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/common.sh"

usage() { echo "usage: $0 <hostname>" >&2; exit 2; }

main() {
  [[ $# -eq 1 ]] || usage
  local host=$1 vmid svc unit
  require_root
  require_cmds pct pass-cli awk
  validate_host "$host"

  vmid=$(find_vmid "$host")
  [[ -n $vmid ]] || die "no container named '$host'"
  pct status "$vmid" | grep -q 'status: running' || die "container $vmid ($host) is not running (pct push needs it running)"

  pass_login
  render_secrets "$host"
  [[ ${#RENDERED[@]} -gt 0 ]] || die "nothing to rotate: secrets/$host/ has no templates"

  push_secrets "$vmid"

  for svc in "${RENDERED[@]}"; do
    for unit in $(units_for_service "$svc"); do
      log "restarting $unit"
      ct_exec "$vmid" "systemctl restart $unit" || die "restart of $unit failed (journalctl -u $unit)"
    done
  done
  log "done: rotated ${RENDERED[*]} on $host (container $vmid)"
}

main "$@"
