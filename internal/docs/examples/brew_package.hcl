brew_package "tools" {
  for_each = toset(["jq", "node@24", "ripgrep"])
  name     = each.key
}

brew_tap "hashicorp" {
  name = "hashicorp/tap"
}

brew_package "terraform" {
  name       = "hashicorp/tap/terraform"
  hold       = true
  depends_on = [brew_tap.hashicorp]
}
