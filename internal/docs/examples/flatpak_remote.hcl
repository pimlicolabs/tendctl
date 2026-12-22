apt_package "flatpak" {
  name = "flatpak"
}

flatpak_remote "flathub" {
  name       = "flathub"
  url        = "https://dl.flathub.org/repo/"
  key        = file("flathub.asc")
  depends_on = [apt_package.flatpak]
}
