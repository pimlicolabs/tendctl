apt_package "locales" {
  name = "locales"
}

locale "english" {
  name       = "en_US.UTF-8"
  depends_on = [apt_package.locales]
}

system_locale "host" {
  lang = locale.english.name
}
