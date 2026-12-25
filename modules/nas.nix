# NAS mounts: TrueNAS dataset <pool>/data/<app>, mounted on every Proxmox node
# at /mnt/nas/<app> (scripts/setup-nas.sh) and bind-mounted into the container
# (MPn= in hosts/<name>/container.conf, with shared=1 so migration works).
#
# Guard: if the NAS mount is missing when the container starts, Proxmox binds
# the node's empty local folder instead, and an app would happily write there.
# Each dataset has a marker file (.nas) at its root. Units listed here refuse
# to start (AssertPathExists, which fails the unit visibly) unless it's there.
#
#   site.nas.<app> = { path = "<path in container>"; units = [ "<unit>" ]; };
#
# Unprivileged containers shift IDs by 100000: a service uid N inside the
# container is uid 100000+N on the NAS. Pin each app's uid/gid in its host file
# and give its dataset that owner on the NAS (see docs/deploy.md).
{ config, lib, ... }:
let
  inherit (lib) mkOption types;
  marker = ".nas";
  guards = lib.foldlAttrs (
    acc: _: m:
    acc
    ++ map (unit: {
      inherit unit;
      path = "${m.path}/${marker}";
    }) m.units
  ) [ ] config.site.nas;
in
{
  options.site.nas = mkOption {
    default = { };
    description = "NAS datasets bind-mounted into this container, and the units that need them.";
    type = types.attrsOf (
      types.submodule {
        options = {
          path = mkOption {
            type = types.str;
            description = "Where the dataset is mounted inside the container.";
          };
          units = mkOption {
            type = types.listOf types.str;
            description = "systemd services that must not start without the dataset.";
          };
        };
      }
    );
  };

  config.systemd.services = lib.mkMerge (
    map (g: { ${g.unit}.unitConfig.AssertPathExists = [ g.path ]; }) guards
  );
}
