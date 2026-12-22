apt_package "pipx" {
  name = "pipx"
}

pipx_package "ansible" {
  name         = "ansible"
  user         = host.user
  include_deps = true
  depends_on   = [apt_package.pipx]
}
