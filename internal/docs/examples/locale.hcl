apt_package "locales" {
  name = "locales"
}

locale "languages" {
  names      = ["de_DE.UTF-8", "fr_FR.UTF-8"]
  depends_on = [apt_package.locales]
}
