variable "domain" {
  default = "example.com"
}

file "caddyfile" {
  path     = "/etc/caddy/Caddyfile"
  content  = templatefile("Caddyfile.tmpl", { domain = var.domain })
  validate = "caddy validate --adapter caddyfile --config %s"
}

file "old_sudoers" {
  path   = "/etc/sudoers.d/90-old-admins"
  absent = true
}
