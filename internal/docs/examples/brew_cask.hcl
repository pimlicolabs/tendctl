brew_cask "apps" {
  for_each = toset(["firefox", "ghostty"])
  name     = each.key
}
