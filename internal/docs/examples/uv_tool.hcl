uv_tool "ruff" {
  name    = "ruff"
  version = "0.14.4"
  user    = host.user
}

uv_tool "mkdocs" {
  name = "mkdocs"
  with = ["mkdocs-material==9.6.0"]
}
