apt_package "venv" {
  name = "python3-venv"
}

user "app" {
  name   = "app"
  system = true
}

directory "app" {
  path  = "/opt/app"
  owner = user.app.name
}

python_venv "app" {
  path       = "${directory.app.path}/venv"
  user       = user.app.name
  depends_on = [apt_package.venv]
}
