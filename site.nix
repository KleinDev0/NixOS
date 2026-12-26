# Site-wide settings shared by every host. This is the main file to edit.
# (Where hosts fetch this repo from when they upgrade themselves: repo.json.)
# Do not put secrets here: everything in this repo ends up world-readable in
# the Nix store.
{
  site = {
    # Login user for SSH. Root login over SSH is disabled.
    adminUser = "admin";

    timeZone = "UTC";
  };
}
