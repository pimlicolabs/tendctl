uv_python "py312" {
  version = "3.12"
}

python_venv "app" {
  path       = "/opt/app-venv"
  python     = "/usr/local/bin/python3.12"
  depends_on = [uv_python.py312]
}
