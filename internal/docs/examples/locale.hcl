apt_package "locales" {
  name = "locales"
}

locale "german" {
  name       = "de_DE.UTF-8"
  depends_on = [apt_package.locales]
}
