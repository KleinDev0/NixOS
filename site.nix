# Site-wide settings shared by every host. This is the main file to edit.
# Do not put secrets here: everything in this repo ends up world-readable in
# the Nix store.
{
  site = {
    # Login user for SSH. Root login over SSH is disabled.
    adminUser = "admin";

    # Public SSH keys allowed to log in as adminUser.
    # Evaluation fails while this list is empty, so a host can't be built
    # that nobody can log in to.
    # TODO: add your key(s), e.g. "ssh-ed25519 AAAA... you@laptop"
    adminSshKeys = [ ];

    # Headscale control server URL that every Tailscale client logs in to.
    # This is the public URL that Pangolin serves (through Newt).
    # TODO: set your real domain.
    headscaleUrl = "https://headscale.example.com";

    # Where hosts fetch this flake from when they auto-upgrade (the default
    # branch of the public GitHub repo). Set to null to turn auto-upgrade off.
    flakeUrl = "github:KleinDev0/NixOS";

    timeZone = "UTC";
  };
}
