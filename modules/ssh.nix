# OpenSSH: the fallback way in when Tailscale is down. Keys only, admin user only.
#
# The admin's public key is not in this repo (it's public, and a key identifies
# you). It lives in Proton Pass (item admin-ssh, see SECRETS.md). Every deploy
# renders secrets/common/admin-ssh.env.tmpl into /var/lib/secrets/admin-ssh.env,
# and the admin-ssh unit below installs it as
# /var/lib/ssh-authorized-keys/<adminUser> (root-owned, 0644: sshd reads it as
# the user). It persists across rebuilds. rotate-secrets.sh re-runs it.
{ config, pkgs, ... }:
let
  user = config.site.adminUser;
  envFile = "${config.site.secretsDir}/admin-ssh.env";
  keyDir = "/var/lib/ssh-authorized-keys";

  # A script file, not inline: systemd would expand $VARS in Exec*= lines.
  installKey = pkgs.writeShellScript "admin-ssh-install-key" ''
    set -euo pipefail
    umask 022
    if [[ -z "''${ADMIN_SSH_KEY:-}" ]]; then
      echo "ADMIN_SSH_KEY is empty in ${envFile}" >&2; exit 1
    fi
    install -d -m 0755 -o root -g root ${keyDir}
    tmp=$(mktemp ${keyDir}/.new.XXXXXX)
    printf '%s\n' "$ADMIN_SSH_KEY" >"$tmp"
    # Refuse anything that isn't a valid public key (and never a private key).
    if grep -q 'PRIVATE KEY' "$tmp" || ! ${pkgs.openssh}/bin/ssh-keygen -l -f "$tmp" >/dev/null; then
      rm -f "$tmp"; echo "ADMIN_SSH_KEY is not a valid SSH public key" >&2; exit 1
    fi
    chmod 0644 "$tmp"
    mv -f "$tmp" ${keyDir}/${user}
  '';
in
{
  services.openssh = {
    enable = true;
    openFirewall = true; # TCP 22 on every interface. The firewall opens nothing else.
    # Also read keys from the runtime-provisioned file (added to the NixOS defaults).
    authorizedKeysFiles = [ "${keyDir}/%u" ];
    settings = {
      PermitRootLogin = "no";
      PasswordAuthentication = false;
      KbdInteractiveAuthentication = false;
      AuthenticationMethods = "publickey";
      AllowUsers = [ user ];
      X11Forwarding = false;
      AllowAgentForwarding = false;
      AllowStreamLocalForwarding = false;
      # Allowed so you can SSH-tunnel to a service's localhost port.
      AllowTcpForwarding = "local";
      MaxAuthTries = 3;
      LoginGraceTime = 30;
      ClientAliveInterval = 300;
      ClientAliveCountMax = 2;
    };
  };

  systemd.services.admin-ssh = {
    description = "Install the admin SSH public key from Proton Pass (${envFile})";
    wantedBy = [ "multi-user.target" ];
    unitConfig.ConditionPathExists = envFile;
    serviceConfig = {
      Type = "oneshot";
      RemainAfterExit = true;
      EnvironmentFile = envFile;
      ExecStart = installKey;
    };
  };
}
