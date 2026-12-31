brew_package "tools" {
  names = ["jq", "node@24", "ripgrep"]
}

brew_tap "hashicorp" {
  name = "hashicorp/tap"
}

brew_package "terraform" {
  name       = "hashicorp/tap/terraform"
  hold       = true
  depends_on = [brew_tap.hashicorp]
}
