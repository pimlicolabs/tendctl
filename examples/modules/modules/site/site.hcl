variable "domain" {
  type = string
}

variable "upstream" {
  description = "Where the app listens."
  type        = string
}

variable "aliases" {
  type    = list(string)
  default = []
}

variable "sites_dir" {
  description = "The directory that the server reads its sites from."
  type        = string
}

file "vhost" {
  path = "${var.sites_dir}/${var.domain}"
  content = templatefile("site.tmpl", {
    names    = concat([var.domain], var.aliases)
    upstream = var.upstream
  })
}

output "url" {
  value      = "https://${var.domain}"
  depends_on = [file.vhost] # what uses the address comes after the site
}
