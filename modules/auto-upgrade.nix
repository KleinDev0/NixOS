# Unattended upgrades.
#
# Each night the host rebuilds from this repo's main branch. The base `nixpkgs`
# input is moved to the newest commit on the stable branch. The pinned
# `nixpkgs-<service>` inputs stay at the commits in flake.lock, so each
# server's primary package only changes when you bump it in the repo and push.
#
# ../repo.json says where the repo is (nixlxc reads the same file):
#   source  "github": the public repo. "gitea": our own server (hosts/gitea).
#           `nixlxc git` changes it, after checking that every host gets there.
#   github, gitea  <owner>/<name> on each of them
#
# From Gitea, a host first copies the repo to its own disk and builds from that:
#   1. over the tailnet, at Gitea's name (MagicDNS)
#   2. else over the certificate network, at Gitea's address there. A host that
#      isn't on the tailnet always ends up here.
#   3. else from last time's copy, so that a broken Gitea doesn't also stop the
#      security updates.
# Both ways are HTTPS and accept only a certificate from our own CA for Gitea's
# name: whoever can answer in its place would decide what every host runs.
{
  config,
  lib,
  pkgs,
  ...
}:
let
  repo = builtins.fromJSON (builtins.readFile ../repo.json);
  tls = config.site.internalTls;
  hostName = config.networking.hostName;
  fromGitea = repo.source == "gitea";

  copy = "/var/lib/nixlxc/repo.git";

  fetchRepo = pkgs.writeShellScriptBin "nixlxc-fetch-repo" ''
    # Copies the repo from Gitea. With --check it only says which ways work.
    set -euo pipefail
    url=https://${tls.giteaName}/${repo.gitea}.git
    copy=${copy}

    # gitea_git name|address <git arguments>
    gitea_git() {
      local options=(-c credential.helper= -c http.sslCAInfo=${tls.rootCert})
      if [[ "$1" == address ]]; then
        # The same name and certificate, without asking DNS.
        options+=(-c "http.curloptResolve=${tls.giteaName}:443:${tls.giteaAddress}")
      fi
      shift
      GIT_TERMINAL_PROMPT=0 ${pkgs.coreutils}/bin/timeout 60 ${lib.getExe pkgs.gitMinimal} "''${options[@]}" "$@"
    }

    if [[ "''${1:-}" == --check ]]; then
      status=1
      for way in name address; do
        if gitea_git "$way" ls-remote --quiet "$url" >/dev/null; then
          echo "$way=yes"
          status=0
        else
          echo "$way=no"
        fi
      done
      exit "$status"
    fi

    if [[ ! -e "$copy/HEAD" ]]; then
      ${lib.getExe pkgs.gitMinimal} init --quiet --bare --initial-branch=main "$copy"
    fi
    for way in name address; do
      if gitea_git "$way" -C "$copy" fetch --quiet --no-tags "$url" +refs/heads/main:refs/heads/main; then
        echo "copied the repo from Gitea, by its $way"
        exit
      fi
    done
    if ${lib.getExe pkgs.gitMinimal} -C "$copy" rev-parse --quiet --verify refs/heads/main >/dev/null; then
      echo "Gitea can't be reached: using the copy from last time" >&2
      exit
    fi
    echo "Gitea can't be reached, and there is no copy from last time" >&2
    exit 1
  '';
in
{
  assertions = [
    {
      assertion = fromGitea || repo.source == "github";
      message = ''repo.json: source must be "github" or "gitea".'';
    }
    {
      assertion = fromGitea && config.system.autoUpgrade.enable -> tls.ready && tls.connected;
      message = "${hostName} upgrades from Gitea, but it has no address in certs/settings.json to reach it at.";
    }
  ];

  system.autoUpgrade = {
    enable = lib.mkDefault true;
    flake = "${if fromGitea then "git+file://${copy}" else "github:${repo.github}"}#${hostName}";
    flags = [
      "--override-input"
      "nixpkgs"
      "github:NixOS/nixpkgs/nixos-26.11"
      "-L"
    ];
    dates = "03:30";
    randomizedDelaySec = "45min";
    persistent = true;
    # A container reboot is quick, and kernel updates come from the Proxmox host anyway.
    allowReboot = false;
  };

  systemd.services.nixos-upgrade = lib.mkIf (fromGitea && config.system.autoUpgrade.enable) {
    preStart = lib.getExe fetchRepo;
    serviceConfig.StateDirectory = "nixlxc";
  };

  # Also before the switch to Gitea: `nixlxc git` runs it with --check first.
  environment.systemPackages = lib.mkIf (tls.ready && tls.connected && !tls.isCA) [ fetchRepo ];
}
