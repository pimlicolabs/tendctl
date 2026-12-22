apt_package "git" {
  name = "git"
}

user "git" {
  name = "git"
  home = "/srv/git"
}

directory "git" {
  path  = user.git.home
  owner = user.git.name
}

git_bare_repo "app" {
  path       = "${directory.git.path}/app.git"
  user       = user.git.name
  depends_on = [apt_package.git]

  lifecycle {
    prevent_destroy = true # it holds what people pushed
  }
}
