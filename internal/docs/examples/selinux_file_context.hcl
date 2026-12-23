dnf_package "semanage" {
  name = "policycoreutils-python-utils"
}

directory "www" {
  path = "/srv/www"
}

selinux_file_context "www" {
  path         = "/srv/www(/.*)?"
  type         = "httpd_sys_content_t"
  depends_on   = [dnf_package.semanage]
  triggered_by = [directory.www]
}
