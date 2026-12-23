git_repo "dotfiles" {
  url  = "https://github.com/example/dotfiles.git"
  path = "${host.home}/dotfiles"
  user = host.user
}

# A release, in a directory made for its user.
user "app" {
  name   = "app"
  system = true
}

git_repo "app" {
  url  = "https://github.com/example/app.git"
  path = "/srv/app"
  tag  = "v1.2.0" # or commit = "<full ID>"
  user = user.app.name
}
