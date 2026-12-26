# Authentik (login for Headscale, over OpenID Connect) + Pangolin Newt.
#
# It has to be public: a device that isn't on the tailnet yet logs in here. Newt
# opens an outbound tunnel to the Pangolin server, which publishes Authentik on
# its public URL. Authentik listens on localhost only.
#
# nixpkgs has the package but no module, so the unit is written here. Users,
# providers and login flows are set up in Authentik itself and live in its database.
# No domains in this file: the repo is public (see SECRETS.md, docs/deploy.md).
#
# Data: PostgreSQL on the container's own disk, over a Unix socket (no password).
# The NAS only gets a dump every night: dataset data/authentik ->
# /mnt/nas/authentik -> /var/backup/authentik. NFS share Mapall 100071/100071
# (NixOS's fixed postgres uid 71 + 100000).
#
# Pinned (manual updates only): authentik, newt.
{
  config,
  lib,
  ...
}:
let
  pinned = config.site.pinnedPkgs;
  dataDir = "/var/lib/authentik";
  backupDir = "/var/backup/authentik"; # the NAS bind mount (container.conf MP0)
in
{
  users.users.authentik = {
    isSystemUser = true;
    group = "authentik";
    home = dataDir;
  };
  users.groups.authentik = { };

  services.postgresql = {
    enable = true;
    ensureDatabases = [ "authentik" ];
    ensureUsers = [
      {
        name = "authentik";
        ensureDBOwnership = true;
      }
    ];
  };

  systemd.services.authentik = {
    description = "Authentik (server and worker)";
    wantedBy = [ "multi-user.target" ];
    wants = [ "network-online.target" ];
    requires = [ "postgresql.target" ];
    after = [
      "network-online.target"
      "postgresql.target"
    ];
    environment = {
      AUTHENTIK_POSTGRESQL__HOST = "/run/postgresql";
      AUTHENTIK_LISTEN__HTTP = "127.0.0.1:9000";
      AUTHENTIK_LISTEN__HTTPS = "127.0.0.1:9443";
      AUTHENTIK_LISTEN__METRICS = "127.0.0.1:9300";
      AUTHENTIK_STORAGE__FILE__PATH = dataDir;
      AUTHENTIK_CERT_DISCOVERY_DIR = "${dataDir}/certs"; # watched, so it has to exist
      AUTHENTIK_DISABLE_UPDATE_CHECK = "true";
      AUTHENTIK_DISABLE_STARTUP_ANALYTICS = "true";
    };
    serviceConfig = {
      ExecStart = "${lib.getExe pinned.authentik.authentik} allinone";
      # AUTHENTIK_SECRET_KEY, AUTHENTIK_BOOTSTRAP_PASSWORD: rendered from
      # secrets/authentik/authentik.env.tmpl.
      EnvironmentFile = "${config.site.secretsDir}/authentik.env";
      User = "authentik";
      Group = "authentik";
      StateDirectory = [
        "authentik"
        "authentik/certs"
      ];
      StateDirectoryMode = "0700";
      WorkingDirectory = dataDir;
      Restart = "always";
      RestartSec = "10s";
      UMask = "0077";
      # hardening
      CapabilityBoundingSet = "";
      NoNewPrivileges = true;
      LockPersonality = true;
      PrivateDevices = true;
      PrivateMounts = true;
      PrivateTmp = true;
      PrivateUsers = true;
      ProtectClock = true;
      ProtectControlGroups = true;
      ProtectHome = true;
      ProtectHostname = true;
      ProtectKernelLogs = true;
      ProtectKernelModules = true;
      ProtectKernelTunables = true;
      ProtectSystem = "strict";
      RestrictAddressFamilies = [
        "AF_INET"
        "AF_INET6"
        "AF_UNIX"
      ];
      RestrictNamespaces = true;
      RestrictRealtime = true;
      RestrictSUIDSGID = true;
      SystemCallArchitectures = "native";
    };
  };

  # Last night's dump and the one before. Before the nightly upgrade (03:30).
  services.postgresqlBackup = {
    enable = true;
    databases = [ "authentik" ];
    location = backupDir;
    startAt = "02:30";
  };

  # Without the NAS only the dump fails; Authentik itself keeps running.
  site.nas.authentik = {
    path = backupDir;
    units = [ "postgresqlBackup-authentik" ];
  };

  services.newt = {
    enable = true;
    package = pinned.newt.fosrl-newt;
    # PANGOLIN_ENDPOINT, NEWT_ID, NEWT_SECRET: rendered from
    # secrets/authentik/newt.env.tmpl. In Pangolin, publish Authentik as an HTTP
    # resource on this site, targeting 127.0.0.1:9000 with SSO OFF.
    environmentFile = "${config.site.secretsDir}/newt.env";
  };

  # This host is public, so it may not open connections to the local network,
  # except for DNS and DHCP. Answers still go out, so SSH from the LAN works.
  # The certificate network (eth1) is left out: only Gitea and the CA answer there,
  # and this host gets the repo from Gitea over it.
  # Private addresses only: a LAN device's public IPv6 address isn't covered.
  networking.firewall.extraCommands = ''
    ip46tables -w -N authentik-no-lan 2>/dev/null || true
    ip46tables -w -F authentik-no-lan
    ip46tables -w -A authentik-no-lan -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN
    # Only what the base firewall needs too (no multiport, no REJECT): a rule that the
    # node's kernel lacks would stop the script before the inbound firewall is in place.
    for port in 53 67 547; do
      ip46tables -w -A authentik-no-lan -p udp --dport "$port" -j RETURN
    done
    ip46tables -w -A authentik-no-lan -p tcp --dport 53 -j RETURN
    for net in 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16 169.254.0.0/16 100.64.0.0/10 224.0.0.0/4; do
      iptables -w -A authentik-no-lan -d "$net" -j DROP
    done
    # TCP and UDP only: IPv6 itself needs ICMP to its neighbours.
    for net in fc00::/7 fe80::/10 ff00::/8; do
      ip6tables -w -A authentik-no-lan -d "$net" -p tcp -j DROP
      ip6tables -w -A authentik-no-lan -d "$net" -p udp -j DROP
    done
    ip46tables -w -C OUTPUT -o eth0 -j authentik-no-lan 2>/dev/null \
      || ip46tables -w -A OUTPUT -o eth0 -j authentik-no-lan
  '';
}
