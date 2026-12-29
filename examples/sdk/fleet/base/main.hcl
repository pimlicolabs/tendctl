file "motd" {
  path    = "/etc/motd"
  content = "${fleet.host.name} is managed by tend.\n"
}
