apt_package "cargo" {
  name = "cargo"
}

cargo_package "ripgrep" {
  name       = "ripgrep"
  version    = "14.1.1"
  features   = ["pcre2"]
  depends_on = [apt_package.cargo]
}
