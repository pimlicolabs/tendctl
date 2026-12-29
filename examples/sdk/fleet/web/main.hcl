variable "port" {
  type = number
}

file "env" {
  path    = "/etc/app.env"
  content = "PORT=${var.port}\n"
}
