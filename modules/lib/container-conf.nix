# Reads hosts/<name>/container.conf the way nixlxc does: KEY=VALUE lines, and
# the last line for a key wins.
{ lib }:
rec {
  get =
    host: key: default:
    let
      file = ../../hosts + "/${host}/container.conf";
      lines = lib.optionals (builtins.pathExists file) (lib.splitString "\n" (builtins.readFile file));
      values = builtins.filter (v: v != null) (map (builtins.match "${key}=(.*)") lines);
      value = if values == [ ] then "" else builtins.head (lib.last values);
    in
    if value == "" then default else value;

  # The machine's name on the tailnet.
  tailnetName = host: get host "TAILNET_NAME" host;
}
