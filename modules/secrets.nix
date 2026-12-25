# Runtime secrets convention. See SECRETS.md and docs/deploy.md.
#
# Secret VALUES never appear in this repo or in the Nix store. The deploy
# script renders secrets/<hostname>/<service>.env.tmpl from Proton Pass and
# pushes the result to /var/lib/secrets/<service>.env (root, 0600) in the
# container. Nix code only ever refers to those file PATHS:
#   - systemd units: EnvironmentFile = "/var/lib/secrets/<service>.env"
#   - modules with a *File option (environmentFile, passwordFile, ...): point it there
#   - config files that must embed a secret: keep a ${VAR} template here and
#     render it at service start with envsubst into a 0700 RuntimeDirectory
#     (the headscale host uses the env-override variant: the app reads
#     its settings from env vars, see hosts/headscale/default.nix)
#
# Never turn a secret into a Nix string, never read one with builtins.readFile,
# and never pass a secret to an option that takes the value itself.
{ lib, ... }:
{
  options.site.secretsDir = lib.mkOption {
    type = lib.types.str;
    default = "/var/lib/secrets";
    readOnly = true;
    description = "Directory where the deploy script places rendered secret files.";
  };

  config.systemd.tmpfiles.rules = [ "d /var/lib/secrets 0700 root root -" ];
}
