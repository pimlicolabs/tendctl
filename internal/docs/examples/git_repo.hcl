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

# One that people commit in: tend clones it, and then leaves it where it is.
git_repo "notes" {
  url  = "https://github.com/example/notes.git"
  path = "${host.home}/notes"
  user = host.user

  lifecycle {
    ignore_changes = ["commit"]
  }
}
