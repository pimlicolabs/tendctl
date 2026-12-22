variable "domain" {
  default = "example.com"
}

file "caddyfile" {
  path     = "/etc/caddy/Caddyfile"
  content  = templatefile("Caddyfile.tmpl", { domain = var.domain })
  validate = "caddy validate --adapter caddyfile --config %s"
}
