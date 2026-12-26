# Gitea: our own Git server, for this repo. Reachable over the tailnet, and by the
# other hosts over the certificate network (modules/internal-tls.nix).
#
# Whoever can write to the main branch here decides what every server runs, as root.
# So nobody can register, and the only account is made below. Reading a public
# repository needs no login: the hosts copy this one without a password
# (modules/auto-upgrade.nix). New repositories are private unless you say otherwise.
#
#   https://<name>.<domain>   web and Git, reading and writing
#   http://<name>             the same, for devices that don't accept our root
#   port 2222                 Git over SSH, with Gitea's own SSH server: port 22 is the
#                             host's, and Tailscale SSH answers it on the tailnet
#
# Data: repositories, SQLite database and keys, on the container's own disk (neither
# Git nor SQLite is safe on NFS). The NAS gets a complete copy every night: dataset
# data/gitea -> /mnt/nas/gitea -> /var/backup/gitea. NFS share Mapall 102003/102003.
#
# Pinned (manual updates only): gitea.
{
  config,
  lib,
  pkgs,
  ...
}:
let
  tls = config.site.internalTls;
  cfg = config.services.gitea;
  gitea = lib.getExe cfg.package;
  port = cfg.settings.server.HTTP_PORT;
  sshPort = cfg.settings.server.SSH_PORT;
  backupDir = "/var/backup/gitea"; # the NAS bind mount (container.conf MP0)

  # This repo, as <owner>/<name>. The owner is the account that is made below.
  repo = lib.splitString "/" (builtins.fromJSON (builtins.readFile ../../repo.json)).gitea;
  owner = builtins.elemAt repo 0;
  repoName = builtins.elemAt repo 1;

  # What Gitea's own commands need to find its settings.
  environment = {
    inherit (config.systemd.services.gitea.environment)
      USER
      HOME
      GITEA_WORK_DIR
      GITEA_CUSTOM
      ;
  };
  hardening = {
    Type = "oneshot";
    User = cfg.user;
    Group = cfg.group;
    PrivateTmp = true;
    PrivateDevices = true;
    ProtectSystem = "strict";
    ProtectHome = true;
    NoNewPrivileges = true;
    CapabilityBoundingSet = "";
  };
in
{
  services.gitea = {
    enable = true;
    package = config.site.pinnedPkgs.gitea.gitea;
    appName = "Gitea";
    settings = {
      server = {
        ROOT_URL = "https://${tls.giteaName}/";
        HTTP_ADDR = "0.0.0.0"; # The firewall limits access to tailscale0.
        HTTP_PORT = 3000;
        START_SSH_SERVER = true;
        BUILTIN_SSH_SERVER_USER = "git";
        SSH_DOMAIN = tls.giteaName;
        SSH_PORT = 2222;
        SSH_LISTEN_PORT = 2222;
        LANDING_PAGE = "explore";
      };
      # Logging in has to work over HTTP too. On the tailnet that is encrypted.
      session.COOKIE_SECURE = false;
      service = {
        DISABLE_REGISTRATION = true;
        DEFAULT_KEEP_EMAIL_PRIVATE = true;
      };
      repository.DEFAULT_PRIVATE = "private";
      # Not used, so off.
      actions.ENABLED = false;
      packages.ENABLED = false;
      oauth2.ENABLED = false;
    };
  };

  # Fixed IDs so the owner on the NAS never changes (see modules/nas.nix).
  users.users.gitea.uid = 2003;
  users.groups.gitea.gid = 2003;

  # The account, its SSH key (the same as for the servers) and the empty repository,
  # so that nixlxc can push to it right away. It only adds what is missing.
  systemd.services.gitea-setup = {
    description = "Make the Gitea account ${owner} and the repository ${repoName}";
    wantedBy = [ "multi-user.target" ];
    requires = [ "gitea.service" ];
    after = [ "gitea.service" ];
    path = [
      pkgs.curl
      pkgs.gawk
      pkgs.gitMinimal
      pkgs.gnused
      pkgs.jq
    ];
    inherit environment;
    script = ''
      set -euo pipefail
      umask 077
      work=$RUNTIME_DIRECTORY
      made=${cfg.stateDir}/.account-made # the account has its password from Proton Pass
      if [[ -z "''${GITEA_ADMIN_PASSWORD:-}" || -z "''${ADMIN_SSH_KEY:-}" ]]; then
        echo "GITEA_ADMIN_PASSWORD or ADMIN_SSH_KEY is not set (see SECRETS.md)" >&2
        exit 1
      fi

      # call <password> <method> <path> [file with JSON]: prints the HTTP status and
      # leaves the answer in $work/answer. The password goes over stdin.
      call() {
        local password=''${1//\\/\\\\}
        password=''${password//\"/\\\"}
        curl -sS --max-time 30 --retry 10 --retry-connrefused -K - -o "$work/answer" -w '%{http_code}' \
          -X "$2" -H 'Content-Type: application/json' ''${4:+--data "@$4"} \
          "http://127.0.0.1:${toString port}/api/v1$3" <<<"user = \"${owner}:$password\""
      }
      expect() { # <what> <status> <accepted status>...
        local what=$1 status=$2
        shift 2
        [[ " $* " == *" $status "* ]] && return
        echo "$what failed: HTTP $status, $(jq -r '.message // empty' "$work/answer" 2>/dev/null)" >&2
        exit 1
      }

      # Gitea's command takes a password only as an argument, which other processes
      # can see. So it makes a random one, which is replaced over the API.
      if [[ ! -e "$made" ]]; then
        if ${gitea} admin user list | awk '$2 == "${owner}" { found = 1 } END { exit !found }'; then
          # An earlier try stopped halfway. Gitea refuses this if it owns anything.
          ${gitea} admin user delete --username ${owner}
        fi
        random=$(${gitea} admin user create --username ${owner} --email ${owner}@noreply.invalid --admin \
          --random-password --random-password-length 40 --must-change-password=false |
          sed -n "s/^generated random password is '\(.*\)'$/\1/p")
        jq -n '{ login_name: "${owner}", source_id: 0, password: env.GITEA_ADMIN_PASSWORD }' >"$work/json"
        status=$(call "$random" PATCH /admin/users/${owner} "$work/json")
        rm -f "$work/json"
        expect "setting the password" "$status" 200
        touch "$made"
        echo "made the account ${owner}"
      fi

      status=$(call "$GITEA_ADMIN_PASSWORD" GET /user/keys)
      if [[ "$status" == 401 || "$status" == 403 ]]; then
        echo "the password was changed in Gitea, or it asks for a second factor: leaving the account as it is"
        exit
      fi
      expect "reading the SSH keys" "$status" 200
      if ! jq -e '(env.ADMIN_SSH_KEY | split(" ")[:2]) as $k | any(.[]; (.key | split(" ")[:2]) == $k)' "$work/answer" >/dev/null; then
        jq -n '{ title: "admin-ssh", key: env.ADMIN_SSH_KEY }' >"$work/json"
        expect "adding the SSH key" "$(call "$GITEA_ADMIN_PASSWORD" POST /user/keys "$work/json")" 201
        echo "added the SSH key"
      fi

      # Without a login readable on our networks: the hosts have no password for it.
      jq -n '{ name: "${repoName}", private: false, default_branch: "main" }' >"$work/json"
      expect "making the repository" "$(call "$GITEA_ADMIN_PASSWORD" POST /user/repos "$work/json")" 201 409
    '';
    serviceConfig = hardening // {
      RemainAfterExit = true;
      RuntimeDirectory = "gitea-setup";
      RuntimeDirectoryMode = "0700";
      ReadWritePaths = [ cfg.stateDir ];
      # Rendered from secrets/gitea/gitea.env.tmpl and secrets/common/admin-ssh.env.tmpl.
      EnvironmentFile = [
        "${config.site.secretsDir}/gitea.env"
        "${config.site.secretsDir}/admin-ssh.env"
      ];
    };
  };

  # A copy that never looks finished unless it is: moved into place when it is
  # complete. It holds the keys and password hashes too. The newest 14 are kept.
  systemd.services.gitea-backup = {
    description = "Copy Gitea's repositories, database and settings to the NAS";
    after = [ "gitea.service" ];
    path = [ pkgs.gitMinimal ];
    inherit environment;
    script = ''
      set -euo pipefail
      umask 077
      name=gitea-$(date -u +%Y-%m-%dT%H%M%SZ).tar.gz
      new=${backupDir}/.$name.partial
      trap 'rm -f -- "$new"' EXIT
      cd /tmp
      ${gitea} dump --quiet --type tar.gz --file "$new" --tempdir /tmp --skip-log --skip-index
      sync "$new"
      mv -- "$new" "${backupDir}/$name"
      echo "saved $name"

      # The names sort by date.
      old=(${backupDir}/gitea-*.tar.gz)
      for ((i = 0; i < ''${#old[@]} - 14; i++)); do
        rm -f -- "''${old[i]}"
      done
    '';
    serviceConfig = hardening // {
      ReadWritePaths = [
        cfg.stateDir # SQLite needs its lock files even to read
        backupDir
      ];
    };
  };

  # Before the nightly upgrade (03:30, modules/auto-upgrade.nix).
  systemd.timers.gitea-backup = {
    wantedBy = [ "timers.target" ];
    timerConfig = {
      OnCalendar = "02:30";
      Persistent = true;
    };
  };

  # Without the NAS only the copy fails; Gitea itself keeps running.
  site.nas.gitea = {
    path = backupDir;
    units = [ "gitea-backup" ];
  };

  # HTTPS next to the HTTP port (modules/internal-tls.nix).
  site.https.port = port;

  networking.firewall.interfaces.tailscale0.allowedTCPPorts = [
    port
    sshPort
  ];
}
