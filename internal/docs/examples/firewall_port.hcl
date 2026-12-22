firewall_port "web" {
  for_each = toset(["80", "443"])
  port     = each.key
}

firewall_port "postgres" {
  port   = 5432
  source = "10.0.0.0/8"
}
