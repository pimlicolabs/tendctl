apt_package "npm" {
  name = "npm"
}

npm_package "typescript" {
  name       = "typescript"
  version    = "5.6.3"
  depends_on = [apt_package.npm]
}
