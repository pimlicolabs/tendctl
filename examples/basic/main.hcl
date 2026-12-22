variable "greeting" {
  default = "hello"
}

directory "app" {
  path            = "/opt/app"
  purge_unmanaged = true
}

file "config" {
  path    = "${directory.app.path}/config.txt"
  content = templatefile("config.tmpl", { greeting = var.greeting, user = host.user, os = host.os.id })
  mode    = "0640"
}

symlink "current" {
  path   = "${directory.app.path}/current"
  target = file.config.path
}

file "motd" {
  path    = "/etc/motd"
  content = "Managed by tend.\n"
}
