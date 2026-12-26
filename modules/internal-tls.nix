# HTTPS for the services, with certificates from our own CA (hosts/ca).
#
# certs/settings.json   the domain, the certificate network and who is on it
#                       (nixlxc reads the same file)
# certs/root.pem        the public root certificate. nixlxc makes it (the
#                       Certificates tab). Until it exists, none of this is on.
#
# A service host sets site.https.port to its app's own port. Caddy then serves
# https://<tailnet name>.<domain> next to the app's HTTP address, which stays
# as it is: no redirect to HTTPS and no HSTS, so a device that doesn't accept
# our root can keep using HTTP.
#
# The certificate network is a virtual network inside Proxmox with no router.
# Caddy asks the CA for certificates over it, and the CA connects back to port
# 443 to check the name (TLS-ALPN-01). Both sides find each other through
# /etc/hosts, so whoever controls the tailnet's DNS can't redirect the check.
#
# Gitea can be reached over the same network, so that every host gets this repo
# from there without needing the tailnet (modules/auto-upgrade.nix). "clients" in
# settings.json are on it for that only: they have no certificate. The other
# services accept nothing there but the CA's check.
{ config, lib, ... }:
let
  inherit (lib) mkOption types;
  conf = import ./lib/container-conf.nix { inherit lib; };
  settings = builtins.fromJSON (builtins.readFile ../certs/settings.json);
  hostName = config.networking.hostName;

  rootCert = ../certs/root.pem;
  ready = builtins.pathExists rootCert;

  caHost = "ca";
  caName = "${caHost}.${settings.domain}";
  isCA = hostName == caHost;
  giteaHost = "gitea";
  address = settings.addresses.${hostName} or settings.clients.${hostName} or null;
  fqdn = host: "${conf.tailnetName host}.${settings.domain}";
  serviceHosts = builtins.removeAttrs settings.addresses [ caHost ];

  # The CA's only network card is on the certificate network; the other hosts
  # have it as their second one.
  interface = if isCA then "eth0" else "eth1";
  port = config.site.https.port;
in
{
  options.site = {
    https.port = mkOption {
      type = types.nullOr types.port;
      default = null;
      description = "The local port of the app that Caddy serves over HTTPS (null: no HTTPS).";
    };
    internalTls = mkOption {
      type = types.raw;
      readOnly = true;
      internal = true;
      description = "The internal CA's settings, for hosts/ca, hosts/gitea and modules/auto-upgrade.nix.";
    };
  };

  config = lib.mkMerge [
    {
      site.internalTls = {
        inherit
          ready
          caName
          rootCert
          isCA
          ;
        inherit (settings) domain;
        address = settings.addresses.${caHost};
        intermediateCert = ../certs/intermediate.pem;
        connected = address != null; # this host is on the certificate network
        giteaName = fqdn giteaHost;
        giteaAddress = settings.addresses.${giteaHost};
      };

      assertions = [
        {
          assertion = port == null || settings.addresses ? ${hostName};
          message = "${hostName} sets site.https.port but is not under addresses in certs/settings.json.";
        }
      ];
    }

    (lib.mkIf ready { security.pki.certificateFiles = [ rootCert ]; })

    (lib.mkIf (ready && address != null) {
      systemd.network.networks.${if isCA then "20-eth0" else "30-certnet"} = {
        matchConfig.Name = interface;
        address = [ "${address}/${toString settings.prefixLength}" ];
        networkConfig = {
          DHCP = "no";
          IPv6AcceptRA = false;
          LinkLocalAddressing = "no";
        };
        linkConfig = {
          MTUBytes = toString settings.mtu;
          # A host must come up normally without this network.
          RequiredForOnline = if isCA then "degraded" else "no";
        };
      };
      networking.firewall.interfaces.${interface}.allowedTCPPorts = lib.optional (
        isCA || hostName == giteaHost
      ) 443;
      networking.hosts =
        if isCA then
          lib.mapAttrs' (host: addr: lib.nameValuePair addr [ (fqdn host) ]) serviceHosts
        else
          { ${settings.addresses.${caHost}} = [ caName ]; };
    })

    (lib.mkIf (ready && port != null) {
      services.caddy = {
        enable = true;
        # HTTP belongs to the app itself (WEB_PORT in container.conf).
        globalConfig = ''
          auto_https disable_redirects
        '';
        virtualHosts.${fqdn hostName}.extraConfig = ''
          tls {
            issuer acme {
              dir https://${caName}/acme/acme/directory
              trusted_roots ${rootCert}
              disable_http_challenge
            }
          }
          reverse_proxy 127.0.0.1:${toString port}
        '';
      };
      networking.firewall.interfaces.tailscale0.allowedTCPPorts = [ 443 ];
      # The CA's check of the name.
      networking.firewall.extraCommands = lib.mkIf (hostName != giteaHost) ''
        iptables -w -A nixos-fw -i ${interface} -s ${settings.addresses.${caHost}} -p tcp --dport 443 -j nixos-fw-accept
      '';
    })
  ];
}
