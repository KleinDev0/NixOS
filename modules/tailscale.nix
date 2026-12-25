# Tailscale on every host, joined to our Headscale tailnet, with Tailscale SSH.
#
# Joining: Headscale pre-auth keys are single-use and short-lived, so none
# are stored anywhere. scripts/deploy-lxc.sh (after the rebuild) and
# scripts/join-tailnet.sh mint a fresh tagged key on the Headscale container,
# push it to /var/lib/secrets/tailscale.env as TAILSCALE_AUTH_KEY, restart
# tailscaled-autoconnect, then delete the file. The node's identity stays in
# /var/lib/tailscale, so it never needs a key again unless it's removed from
# Headscale.
#
# The tailscale module wants a file containing only the key, so the
# autoconnect unit renders one from a template into a root-only
# RuntimeDirectory at start. The key never enters the Nix store. With no env
# file (the normal state after joining), or an empty or "none" key,
# autoconnect is skipped, not failed, so boots and rebuilds never depend on
# an expired key. Manual join:
#   sudo tailscale up --login-server <site.headscaleUrl> --ssh --auth-key <key>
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
