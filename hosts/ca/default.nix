# The internal certificate authority: step-ca, for the services' HTTPS.
#
# It is on the certificate network only (certs/settings.json): no tailnet, no
# internet, no SSH, one open port. Reach it with `pct enter` on its node.
# Because it is offline it can't upgrade itself: nixlxc builds its system on
# the dev box and copies it in (OFFLINE=yes in container.conf).
#
# The root key is never here. The intermediate key comes from Proton Pass
# (secrets/ca/step-ca-keys.env.tmpl) and signs certificates for *.<domain>
# only, for 90 days, after checking that the asking host answers to the name.
{
  config,
  lib,
  pkgs,
  ...
}:
let
  tls = config.site.internalTls;
  envFile = "${config.site.secretsDir}/step-ca-keys.env";
  keyDir = "/run/step-ca-keys";
  lifetime = "2160h"; # 90 days; Caddy renews with a third of it left

  # A script file, not inline: systemd would expand $VARS in Exec*= lines.
  installKey = pkgs.writeShellScript "step-ca-install-key" ''
    set -euo pipefail
    umask 077
    if [[ -z "''${INTERMEDIATE_KEY_B64:-}" ]]; then
      echo "INTERMEDIATE_KEY_B64 is empty in ${envFile}" >&2; exit 1
    fi
    printf '%s' "$INTERMEDIATE_KEY_B64" | ${pkgs.coreutils}/bin/base64 -d >${keyDir}/intermediate.key
    want=$(${lib.getExe pkgs.openssl} x509 -in ${tls.intermediateCert} -noout -pubkey)
    have=$(${lib.getExe pkgs.openssl} pkey -in ${keyDir}/intermediate.key -pubout)
    if [[ "$want" != "$have" ]]; then
      echo "the intermediate key does not belong to certs/intermediate.pem" >&2; exit 1
    fi
  '';
in
{
  services.step-ca = lib.mkIf tls.ready {
    enable = true;
    inherit (tls) address;
    port = 443;
    settings = {
      root = "${tls.rootCert}";
      crt = "${tls.intermediateCert}";
      key = "/run/credentials/step-ca.service/intermediate_key";
      dnsNames = [ tls.caName ];
      logger.format = "text";
      db = {
        type = "badgerv2";
        dataSource = "/var/lib/step-ca/db";
      };
      authority = {
        policy.x509.allow.dns = [ "*.${tls.domain}" ];
        provisioners = [
          {
            type = "ACME";
            name = "acme";
            challenges = [ "tls-alpn-01" ];
            claims = {
              defaultTLSCertDuration = lifetime;
              maxTLSCertDuration = lifetime;
            };
          }
        ];
      };
    };
  };

  systemd.services = lib.mkMerge [
    { tailscaled-set.enable = false; }
    (lib.mkIf tls.ready {
      step-ca-keys = {
        description = "Unpack the intermediate key from Proton Pass (${envFile})";
        unitConfig.ConditionPathExists = envFile;
        serviceConfig = {
          Type = "oneshot";
          RemainAfterExit = true;
          RuntimeDirectory = "step-ca-keys";
          RuntimeDirectoryMode = "0700";
          EnvironmentFile = envFile;
          ExecStart = installKey;
        };
      };
      step-ca = {
        # Restarting step-ca-keys (nixlxc rotate) restarts step-ca too.
        requires = [ "step-ca-keys.service" ];
        after = [
          "step-ca-keys.service"
          "network-online.target"
        ];
        wants = [ "network-online.target" ];
        serviceConfig.LoadCredential = [ "intermediate_key:${keyDir}/intermediate.key" ];
      };
    })
  ];

  services.openssh.enable = lib.mkForce false;
  services.tailscale.enable = lib.mkForce false;
  system.autoUpgrade.enable = lib.mkForce false;
}
