# Who may reach what on the tailnet. Anything not granted here is blocked.
# How to change it and how to undo it: docs/deploy.md, "Who can reach what".
#
# The repo is public: tags, groups, autogroups and ports only. The admin's user
# name is the one exception. No email addresses, domains, devices or addresses.
#
# There is no `ssh` section on purpose. It would turn on Tailscale SSH, which
# lets people in without an SSH key, and `admin` has passwordless sudo. Without
# it Tailscale SSH refuses everyone. Port 22 below is meant for OpenSSH, which gets
# it only on hosts without `tailscale up --ssh` (docs/deploy.md).
{
  config,
  inputs,
  lib,
  pkgs,
  ...
}:
let
  admin = "klein"; # a Headscale user

  # What the hosts themselves open on the tailnet: the apps' own HTTP ports, and
  # 443 where there is HTTPS. A new host's ports are included without a change here.
  servicePorts = lib.concatMap (
    host: host.config.networking.firewall.interfaces.tailscale0.allowedTCPPorts or [ ]
  ) (lib.attrValues inputs.self.nixosConfigurations);

  policy = {
    groups."group:admins" = [ "${admin}@" ];

    # nixlxc joins every server with this tag. Without an owner here, Headscale
    # doesn't know the tag and refuses this policy.
    tagOwners."tag:services" = [ "group:admins" ];

    grants = [
      # Everyone's own devices (servers are tagged, so they aren't members) reach
      # the services. Port 80 is redirected to the app (WEB_PORT in container.conf).
      {
        src = [ "autogroup:member" ];
        dst = [ "tag:services" ];
        ip = map (port: "tcp:${toString port}") (lib.unique ([ 80 ] ++ servicePorts));
      }
      # Only admins reach OpenSSH on the servers.
      {
        src = [ "group:admins" ];
        dst = [ "tag:services" ];
        ip = [ "tcp:22" ];
      }
      # Everyone reaches their own other devices, not other people's.
      {
        src = [ "autogroup:member" ];
        dst = [ "autogroup:self" ];
        ip = [ "*" ];
      }
    ];
  };
in
{
  services.headscale.settings.policy = {
    mode = "file";
    path = pkgs.writeText "headscale-policy.json" (builtins.toJSON policy);
  };

  # The policy may name a user that doesn't exist yet: Headscale starts anyway
  # and the group is empty until then. This only ever adds the user.
  systemd.services.headscale-admin-user = {
    description = "Create the Headscale user ${admin} if it is missing";
    wantedBy = [ "multi-user.target" ];
    wants = [ "headscale.service" ];
    after = [ "headscale.service" ];
    path = [
      config.services.headscale.package
      pkgs.jq
    ];
    script = ''
      # Headscale counts as started before it answers.
      for ((i = 0; i < 40; i++)); do
        if users=$(headscale users list --name ${admin} -o json); then
          if jq -e 'any(.[]?; .name == "${admin}")' <<<"$users" >/dev/null; then
            echo "${admin} already exists"
          else
            headscale users create ${admin}
          fi
          exit
        fi
        sleep 5
      done
      echo "Headscale doesn't answer" >&2
      exit 1
    '';
    serviceConfig = {
      Type = "oneshot";
      RemainAfterExit = true;
      User = config.services.headscale.user;
      Group = config.services.headscale.group;
    };
  };
}
