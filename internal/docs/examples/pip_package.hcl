apt_package "venv" {
  name = "python3-venv"
}

python_venv "app" {
  path       = "/opt/app-venv"
  depends_on = [apt_package.venv]
}

pip_package "requests" {
  venv         = python_venv.app.path
  name         = "requests"
  version      = "2.32.3"
  extras       = ["socks"]
  triggered_by = [python_venv.app] # install again when the environment is rebuilt
}
