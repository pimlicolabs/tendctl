apt_package "tools" {
  for_each = toset(["curl", "jq", "ripgrep"])
  name     = each.key
}
