# Headscale (Tailscale control server) + Pangolin Newt.
#
# Newt opens an outbound tunnel to the public Pangolin server, and Pangolin
# publishes Headscale on its public URL. Nothing on this host takes inbound
# traffic from the internet. Headscale listens on localhost only.
#
# No domains in this file: the repo is public. The Headscale URL, MagicDNS
# domain and Pangolin endpoint come from Proton Pass at runtime, through
# /var/lib/secrets/{headscale,newt}.env (see SECRETS.md). Headscale reads
# HEADSCALE_<SETTING> environment variables over its config file, and Newt
# reads PANGOLIN_ENDPOINT.
#
# Data: a SQLite database and the server's private keys, on the container's own
# disk. SQLite must not run from NFS (its locking is unreliable there), so the NAS
# only gets a consistent copy every night: dataset data/headscale ->
# /mnt/nas/headscale -> /var/backup/headscale. NFS share Mapall 100000/100000.
#
# Pinned (manual updates only): headscale, newt.
{
  config,
  lib,
  pkgs,
  ...
}:
let
  pinned = config.site.pinnedPkgs;
  envFile = "${config.site.secretsDir}/headscale.env";
  dataDir = "/var/lib/headscale";
  backupDir = "/var/backup/headscale"; # the NAS bind mount (container.conf MP0)

  # Refuse to start with the placeholders below rather than run with them.
  # (A script file, not inline: systemd would expand $VARS in Exec*= lines.)
  requireRuntimeSettings = pkgs.writeShellScript "headscale-require-runtime-settings" ''
    for v in HEADSCALE_SERVER_URL HEADSCALE_DNS_BASE_DOMAIN; do
      if [[ -z "''${!v:-}" ]]; then
        echo "$v is not set: ${envFile} missing or incomplete (see SECRETS.md)" >&2
        exit 1
      fi
    done
    # A mistake here would otherwise only show after nixlxc has reported success.
    if [[ "''${HEADSCALE_OIDC_ISSUER:-none}" != none ]]; then
      if [[ ! "$HEADSCALE_OIDC_ISSUER" =~ ^https?://[^/]+/ ]]; then
        echo "HEADSCALE_OIDC_ISSUER must be \"none\" or a full address, starting with https://" >&2
        exit 1
      fi
      for v in HEADSCALE_OIDC_CLIENT_ID HEADSCALE_OIDC_CLIENT_SECRET; do
        if [[ "''${!v:-none}" == none ]]; then
          echo "$v is not set, but HEADSCALE_OIDC_ISSUER is" >&2
          exit 1
        fi
      done
    fi
  '';
in
{
  imports = [ ./policy.nix ]; # who may reach what

  services.headscale = {
    enable = true;
    package = pinned.headscale.headscale;
    address = "127.0.0.1";
    port = 8080;
    settings = {
      # Placeholders only, overridden at runtime by HEADSCALE_SERVER_URL and
      # HEADSCALE_DNS_BASE_DOMAIN from the env file. The service won't start without them.
      server_url = "https://headscale.invalid";
      dns = {
        magic_dns = true;
        # MagicDNS suffix: hosts resolve as <host>.<base_domain>.
        base_domain = "tailnet.invalid";
        override_local_dns = true;
        nameservers.global = [
          "1.1.1.1"
          "9.9.9.9"
        ];
      };
      logtail.enabled = false;
      # New devices log in at Authentik (hosts/authentik). Its address and the
      # client come from the env file (HEADSCALE_OIDC_*).
      oidc = {
        # Devices that have already joined must not depend on Authentik.
        only_start_if_oidc_is_available = false;
        # The group in Authentik whose members may join.
        allowed_groups = [ "tailnet" ];
        pkce.enabled = true;
      };
    };
  };

  systemd.services.headscale.serviceConfig = {
    EnvironmentFile = envFile;
    ExecStartPre = [ requireRuntimeSettings ];
  };

  # Headscale looks for the login provider once, when it starts, and does without
  # it until the next restart if it isn't there. After a power cut Authentik takes
  # longer to start, so give it about two minutes. "none" means not set up yet.
  systemd.services.headscale.script = lib.mkBefore ''
    if [[ "''${HEADSCALE_OIDC_ISSUER:-none}" == none ]]; then
      unset HEADSCALE_OIDC_ISSUER HEADSCALE_OIDC_CLIENT_ID HEADSCALE_OIDC_CLIENT_SECRET
    else
      deadline=$((SECONDS + 120))
      until ${lib.getExe pkgs.curl} -fsS -m 30 -o /dev/null \
        "''${HEADSCALE_OIDC_ISSUER%/}/.well-known/openid-configuration"; do
        if ((SECONDS >= deadline)); then
          echo "the login provider doesn't answer; starting without it" >&2
          break
        fi
        sleep 5
      done
    fi
  '';

  # A copy that never looks finished unless it is: made and checked on the local
  # disk, then moved into place on the NAS. The newest 14 are kept.
  systemd.services.headscale-backup = {
    description = "Copy Headscale's database and keys to the NAS";
    path = [
      pkgs.sqlite
      pkgs.gnutar
      pkgs.gzip
    ];
    script = ''
      set -euo pipefail
      umask 077
      work=$(mktemp -d)
      new=
      trap 'rm -rf -- "$work" ''${new:+"$new"}' EXIT

      sqlite3 ${dataDir}/db.sqlite ".timeout 30000" ".backup $work/db.sqlite"
      check=$(sqlite3 "$work/db.sqlite" "PRAGMA integrity_check")
      if [[ "$check" != ok ]]; then
        echo "the copy of the database is damaged: $check" >&2
        exit 1
      fi
      cp ${dataDir}/noise_private.key "$work/"
      if [[ -e ${dataDir}/derp_server_private.key ]]; then
        cp ${dataDir}/derp_server_private.key "$work/"
      fi

      name=headscale-$(date -u +%Y-%m-%dT%H%M%SZ).tar.gz
      new=${backupDir}/.$name.partial
      tar -czf "$new" -C "$work" .
      sync "$new"
      mv -- "$new" "${backupDir}/$name"
      new=
      echo "saved $name"

      # The names sort by date.
      old=(${backupDir}/headscale-*.tar.gz)
      for ((i = 0; i < ''${#old[@]} - 14; i++)); do
        rm -f -- "''${old[i]}"
      done
    '';
    serviceConfig = {
      Type = "oneshot";
      User = config.services.headscale.user;
      Group = config.services.headscale.group;
      PrivateTmp = true;
      ProtectSystem = "strict";
      ProtectHome = true;
      PrivateNetwork = true;
      NoNewPrivileges = true;
      ReadWritePaths = [
        dataDir # SQLite needs its lock files even to read
        backupDir
      ];
    };
  };

  # Before the nightly upgrade (03:30, modules/auto-upgrade.nix).
  systemd.timers.headscale-backup = {
    wantedBy = [ "timers.target" ];
    timerConfig = {
      OnCalendar = "02:30";
      Persistent = true;
    };
  };

  # Without the NAS only the copy fails; Headscale itself keeps running.
  site.nas.headscale = {
    path = backupDir;
    units = [ "headscale-backup" ];
  };

  services.newt = {
    enable = true;
    package = pinned.newt.fosrl-newt;
    # PANGOLIN_ENDPOINT, NEWT_ID, NEWT_SECRET: rendered from
    # secrets/headscale/newt.env.tmpl. In Pangolin, publish Headscale as an HTTP
    # resource on this site, targeting 127.0.0.1:8080 with SSO OFF (Tailscale
    # clients can't do browser SSO). See docs/deploy.md.
    environmentFile = "${config.site.secretsDir}/newt.env";
  };
}
