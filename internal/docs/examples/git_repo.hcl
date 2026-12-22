git_repo "dotfiles" {
  url  = "https://github.com/example/dotfiles.git"
  path = "${host.home}/dotfiles"
  user = host.user
}
