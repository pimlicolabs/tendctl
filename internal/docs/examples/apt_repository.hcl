apt_repository "github_cli" {
  name  = "github-cli"
  url   = "https://cli.github.com/packages"
  suite = "stable"
  key   = file("github-cli.asc")
}

apt_package "gh" {
  name       = "gh"
  depends_on = [apt_repository.github_cli]
}
