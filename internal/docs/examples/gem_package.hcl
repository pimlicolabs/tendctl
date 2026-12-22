apt_package "ruby" {
  name = "ruby"
}

gem_package "rake" {
  name       = "rake"
  version    = "13.2.1"
  depends_on = [apt_package.ruby]
}
