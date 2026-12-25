#!/usr/bin/env bash
# rotate-secrets.sh <hostname>
#
# Re-render every secret for an existing container from Proton Pass, push the
# files in, and restart the services that read them. systemd only reads an
# EnvironmentFile when a unit starts, so the restart is what applies the change.
# Works for a container on any node in the cluster.
# Run as root on a Proxmox node from a checkout of this repo.

# shellcheck source=lib/common.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/common.sh"

usage() { echo "usage: $0 <hostname>" >&2; exit 2; }

main() {
  [[ $# -eq 1 ]] || usage
  local host=$1 vmid svc unit
  require_root
  require_cmds pct pvesh pass-cli awk jq ssh
  validate_host "$host"
  host_has_secrets "$host" || die "nothing to rotate: secrets/$host/ has no templates"

  vmid=$(find_vmid "$host")
  [[ -n $vmid ]] || die "no container named '$host' in the cluster"
  ct_running "$vmid" || die "container $vmid ($host) is not running (pct push needs it running)"
  log "$host is container $vmid on $(node_of "$vmid")"

  pass_login viewer
  render_secrets "$host"
  require_admin_ssh_rendered "$host"
  push_secrets "$host" "$vmid"

  for svc in ${RENDERED[$host]}; do
    for unit in $(units_for_service "$svc"); do
      log "restarting $unit"
      ct_exec "$vmid" "systemctl restart $unit" || die "restart of $unit failed (journalctl -u $unit)"
    done
  done
  install_admin_ssh "$vmid" \
    || die "the admin SSH key is not installed on $host (journalctl -u $ADMIN_SSH_SVC in the container). SSH logins will be refused until it is"
  log "done: rotated ${RENDERED[$host]} on $host (container $vmid)"
}

main "$@"
