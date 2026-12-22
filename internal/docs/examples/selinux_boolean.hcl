dnf_package "semanage" {
  when = host.selinux != "disabled"
  name = "policycoreutils-python-utils"
}

selinux_boolean "httpd_connect" {
  when       = host.selinux != "disabled"
  name       = "httpd_can_network_connect"
  value      = true
  depends_on = [dnf_package.semanage]
}
