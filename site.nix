# Site-wide settings shared by every host. This is the main file to edit.
# Do not put secrets here: everything in this repo ends up world-readable in
# the Nix store.
{
  site = {
    # Login user for SSH. Root login over SSH is disabled.
    adminUser = "admin";

    # Where hosts fetch this flake from when they auto-upgrade (the default
    # branch of the public GitHub repo). Set to null to turn auto-upgrade off.
    flakeUrl = "github:KleinDev0/NixOS";

    timeZone = "UTC";
  };
}
