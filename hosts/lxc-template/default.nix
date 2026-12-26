# Base template image: the shared modules and no service.
# Every container is created from this tarball and then switched to its own
# host config by `nixlxc deploy`. Build it with:
#   nix build .#lxc-template
{
  # Only runs for the few minutes until that switch.
  system.autoUpgrade.enable = false;
}
