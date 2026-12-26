# `nix flake check`: starts this host's Headscale with its real settings and
# policy, adds made-up devices and asks Headscale itself who reaches what.
# No network needed: only the relay list, which is normally downloaded, is replaced.
{
  config,
  curl,
  jq,
  runCommand,
  writeText,
}:
let
  hs = config.services.headscale;

  # A small list of relays that is never contacted.
  relays = writeText "derp.yaml" ''
    regions:
      900:
        regionid: 900
        regioncode: test
        regionname: test
        nodes:
          - { name: 900a, regionid: 900, hostname: relay.invalid }
  '';

  # Headscale's own policy tests. They can't express autogroup:self.
  tests = writeText "tests.json" (
    builtins.toJSON [
      {
        src = "klein@";
        proto = "tcp";
        accept = [
          "tag:services:22"
          "tag:services:80"
          "tag:services:443"
        ];
        deny = [
          "tag:services:5432"
          "guest@:22"
        ];
      }
      {
        src = "guest@";
        proto = "tcp";
        accept = [
          "tag:services:80"
          "tag:services:443"
        ];
        deny = [
          "tag:services:22"
          "tag:services:5432"
          "klein@:22"
        ];
      }
      {
        src = "tag:services";
        deny = [
          "tag:services:22"
          "tag:services:80"
          "tag:services:443"
          "autogroup:member:22"
          "autogroup:member:443"
        ];
      }
    ]
  );
in
runCommand "headscale-policy-check"
  {
    nativeBuildInputs = [
      curl
      hs.package
      jq
    ];
    env = {
      HEADSCALE_CONFIG = hs.configFile;
      HEADSCALE_SERVER_URL = "https://hs.example.com";
      HEADSCALE_DNS_BASE_DOMAIN = "c2";
      HEADSCALE_DERP_URLS = " "; # an empty list; "" would be ignored
      HEADSCALE_DERP_PATHS = relays;
    };
  }
  ''
    export HOME=$PWD
    export HEADSCALE_UNIX_SOCKET=$PWD/hs.sock
    export HEADSCALE_NOISE_PRIVATE_KEY_PATH=$PWD/noise.key
    export HEADSCALE_DATABASE_SQLITE_PATH=$PWD/db.sqlite

    headscale serve >log 2>&1 &
    trap 'kill %1; [[ -e $out ]] || cat log' EXIT
    until curl -fsS -o /dev/null http://${hs.address}:${toString hs.port}/health 2>/dev/null; do
      # It stopped (refused the policy or the settings), or it hangs.
      [[ -n $(jobs -r) ]] && ((SECONDS < 60)) || exit 1
      sleep 1
    done

    adminUser=${config.systemd.services.headscale-admin-user.serviceConfig.ExecStart}

    # With a login provider, the unit must leave the admin to it.
    HEADSCALE_OIDC_ISSUER=https://login.example.com/ $adminUser | grep "login provider"
    headscale users list -o json | jq -e 'length == 0'

    # Without one it adds the admin. The second time it must do nothing.
    HEADSCALE_OIDC_ISSUER=none HEADSCALE_OIDC_CLIENT_ID=none HEADSCALE_OIDC_CLIENT_SECRET=none $adminUser
    $adminUser | grep "already exists"
    headscale users create guest

    # nixlxc makes a server's key like this, without a user.
    headscale preauthkeys create --tags tag:services --expiration 10m -o json | jq -e '.key != ""'

    device() { # name, user
      local id
      id=hskey-authreq-$(printf '%-24s' "$1" | tr ' ' x)
      headscale debug create-node --name "$1" --user "$2" --key "$id" >/dev/null
      headscale auth register --user "$2" --auth-id "$id" -o json | jq -r .id
    }
    device phone klein
    device laptop guest
    for server in server1 server2; do
      headscale nodes tag --force --identifier "$(device "$server" klein)" --tags tag:services
    done

    jq --slurpfile tests ${tests} '.tests = $tests[0]' ${hs.settings.policy.path} >policy.json
    headscale policy check --file policy.json

    touch $out
  ''
