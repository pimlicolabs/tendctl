firewall_port "web" {
  ports = [80, 443]
}

firewall_port "postgres" {
  port   = 5432
  source = "10.0.0.0/8"
}
