brew_tap "tools" {
  name  = "acme/tools"
  url   = "https://git.example.com/acme/homebrew-tools.git"
  trust = true
}

brew_package "deploy" {
  name       = "acme/tools/deploy"
  depends_on = [brew_tap.tools]
}
