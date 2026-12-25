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
# Pinned (manual updates only): headscale, newt.
{ config, pkgs, ... }:
let
  pinned = config.site.pinnedPkgs;
  envFile = "${config.site.secretsDir}/headscale.env";

  # Refuse to start with the placeholders below rather than run with them.
  # (A script file, not inline: systemd would expand $VARS in Exec*= lines.)
  requireRuntimeSettings = pkgs.writeShellScript "headscale-require-runtime-settings" ''
    for v in HEADSCALE_SERVER_URL HEADSCALE_DNS_BASE_DOMAIN; do
      if [[ -z "''${!v:-}" ]]; then
        echo "$v is not set: ${envFile} missing or incomplete (see SECRETS.md)" >&2
        exit 1
      fi
    done
  '';
in
{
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
    };
  };

  systemd.services.headscale.serviceConfig = {
    EnvironmentFile = envFile;
    ExecStartPre = [ requireRuntimeSettings ];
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
