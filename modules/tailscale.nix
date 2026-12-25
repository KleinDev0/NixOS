# Tailscale on every host, joined to our Headscale tailnet, with Tailscale SSH.
#
# Join key: /var/lib/secrets/tailscale.env holds TAILSCALE_AUTH_KEY (a
# Headscale pre-auth key), pushed by scripts/deploy-lxc.sh. The tailscale
# module wants a file containing only the key, so the autoconnect unit renders
# one from a template into a root-only RuntimeDirectory at start. The key
# never enters the Nix store.
#
# If the env file is missing, or the key is "none" (used for the Headscale
# host's first deploy, before Headscale exists), autoconnect is skipped
# without failing. Join later by rotating the secret
# (scripts/rotate-secrets.sh), or by hand:
#   sudo tailscale up --login-server <site.headscaleUrl> --ssh
{ config, pkgs, ... }:
let
  envFile = "${config.site.secretsDir}/tailscale.env";
  runDir = "/run/tailscale-autoconnect";
  # Non-secret template: just the variable name.
  authKeyTemplate = pkgs.writeText "tailscale-authkey.tmpl" "\${TAILSCALE_AUTH_KEY}";

  # These run as script files, not inline `bash -c '...'`: systemd expands
  # $VARS in Exec*= lines itself, which would put the key on the command line
  # where `ps` shows it to every user.
  hasRealKey = pkgs.writeShellScript "tailscale-has-auth-key" ''
    [[ -n "''${TAILSCALE_AUTH_KEY:-}" && "$TAILSCALE_AUTH_KEY" != none ]]
  '';
  renderAuthKey = pkgs.writeShellScript "tailscale-render-auth-key" ''
    umask 077
    ${pkgs.gettext}/bin/envsubst '$TAILSCALE_AUTH_KEY' < ${authKeyTemplate} > ${runDir}/authkey
  '';
in
{
  services.tailscale = {
    enable = true;
    # No inbound port opened. Tailscale gets through NAT using outbound connections.
    openFirewall = false;
    authKeyFile = "${runDir}/authkey";
    extraUpFlags = [
      "--login-server=${config.site.headscaleUrl}"
      "--ssh"
    ];
    # Applied on every start, even if the node was joined manually.
    extraSetFlags = [ "--ssh" ];
  };

  systemd.services.tailscaled-autoconnect = {
    unitConfig.ConditionPathExists = envFile;
    serviceConfig = {
      EnvironmentFile = envFile;
      RuntimeDirectory = "tailscale-autoconnect";
      RuntimeDirectoryMode = "0700";
      # Skip (not fail) when no real key has been provisioned yet.
      ExecCondition = hasRealKey;
      ExecStartPre = renderAuthKey;
    };
  };
}
