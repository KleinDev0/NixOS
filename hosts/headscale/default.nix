# Headscale (Tailscale control server) + Pangolin Newt.
#
# Newt opens an outbound tunnel to the public Pangolin server, and Pangolin
# publishes Headscale on site.headscaleUrl. Nothing on this host takes
# inbound traffic from the internet. Headscale listens on localhost only.
#
# Pinned (manual updates only): headscale, newt.
{ config, lib, ... }:
let
  pinned = config.site.pinnedPkgs;
  headscalePort = 8080;
  headscaleDomain = lib.removePrefix "https://" config.site.headscaleUrl;
in
{
  services.headscale = {
    enable = true;
    package = pinned.headscale.headscale;
    address = "127.0.0.1";
    port = headscalePort;
    settings = {
      server_url = config.site.headscaleUrl;
      dns = {
        magic_dns = true;
        # MagicDNS suffix: hosts resolve as <host>.<base_domain>.
        # It must not be the domain in server_url (or a parent of it).
        # TODO: pick your tailnet domain.
        base_domain = "tailnet.example.internal";
        override_local_dns = true;
        nameservers.global = [
          "1.1.1.1"
          "9.9.9.9"
        ];
      };
      logtail.enabled = false;
    };
  };

  services.newt = {
    enable = true;
    package = pinned.newt.fosrl-newt;
    settings = {
      # TODO: your public Pangolin server.
      endpoint = "https://pangolin.example.com";
    };
    # Holds NEWT_ID and NEWT_SECRET (from Pangolin when you create the site).
    # Provision by hand (root-only, mode 0400) until secrets management is set up.
    environmentFile = "/var/lib/secrets/newt.env";
    # Declares the public resource in Pangolin. Tailscale clients can't do
    # browser SSO, so Pangolin auth must be off for this resource.
    blueprint.proxy-resources.headscale = {
      name = "Headscale";
      protocol = "http";
      full-domain = headscaleDomain;
      targets = [
        {
          hostname = "127.0.0.1";
          method = "http";
          port = headscalePort;
        }
      ];
      auth.sso-enabled = false;
    };
  };
}
