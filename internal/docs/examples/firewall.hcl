apt_package "ufw" {
  name = "ufw"
}

firewall_port "ssh" {
  port       = 22
  depends_on = [apt_package.ufw]
}

firewall "host" {
  depends_on = [apt_package.ufw, firewall_port.ssh]
}
