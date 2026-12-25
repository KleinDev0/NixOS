# OpenSSH: the fallback way in when Tailscale is down. Keys only, admin user only.
{ config, ... }:
{
  services.openssh = {
    enable = true;
    openFirewall = true; # TCP 22 on every interface. The firewall opens nothing else.
    settings = {
      PermitRootLogin = "no";
      PasswordAuthentication = false;
      KbdInteractiveAuthentication = false;
      AuthenticationMethods = "publickey";
      AllowUsers = [ config.site.adminUser ];
      X11Forwarding = false;
      AllowAgentForwarding = false;
      AllowStreamLocalForwarding = false;
      # Allowed so you can SSH-tunnel to a service's localhost port.
      AllowTcpForwarding = "local";
      MaxAuthTries = 3;
      LoginGraceTime = 30;
      ClientAliveInterval = 300;
      ClientAliveCountMax = 2;
    };
  };
}
