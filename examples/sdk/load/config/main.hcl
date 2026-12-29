variable "domain" {}

variable "ports" {
  type    = list(number)
  default = [3000]
}

directory "app" {
  path = "/srv/app"
}

file "env" {
  path    = "${directory.app.path}/app.env"
  content = "DOMAIN=${var.domain}\nPORTS=${join(",", var.ports)}\n"
}
