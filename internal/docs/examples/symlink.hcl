symlink "python" {
  path   = "/usr/local/bin/python"
  target = "/usr/bin/python3"
}

apt_package "nginx" {
  name = "nginx"
}

# A package's default site, deleted in the apply that installs the package too.
symlink "nginx_default" {
  path       = "/etc/nginx/sites-enabled/default"
  absent     = true
  depends_on = [apt_package.nginx]
}
