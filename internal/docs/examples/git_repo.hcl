git_repo "dotfiles" {
  url  = "https://github.com/example/dotfiles.git"
  path = "${host.home}/dotfiles"
  user = host.user
}

# A release, in a directory that its user could not make in /srv.
user "app" {
  name   = "app"
  system = true
}

directory "app" {
  path  = "/srv/app"
  owner = user.app.name
}

git_repo "app" {
  url  = "https://github.com/example/app.git"
  path = directory.app.path
  tag  = "v1.2.0" # or commit = "<full ID>"
  user = user.app.name
}
