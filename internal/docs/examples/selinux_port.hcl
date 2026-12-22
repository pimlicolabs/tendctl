dnf_package "semanage" {
  name = "policycoreutils-python-utils"
}

selinux_port "app" {
  port       = 8099
  type       = "http_port_t"
  depends_on = [dnf_package.semanage]
}
