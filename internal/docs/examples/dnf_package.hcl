dnf_package "tools" {
  for_each = toset(["git", "jq", "tar"])
  name     = each.key
}

dnf_package "telnet" {
  name   = "telnet"
  absent = true
}
