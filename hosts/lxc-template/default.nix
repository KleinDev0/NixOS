# Base template image: the shared modules and no service.
# Every container is created from this tarball and then switched to its own
# host config by scripts/deploy-lxc.sh. Build it with:
#   nix build .#lxc-template
{ }
