flatpak_remote "flathub" {
  name = "flathub"
  url  = "https://dl.flathub.org/repo/"
  key  = file("flathub.asc")
}

flatpak_package "vlc" {
  name   = "org.videolan.VLC"
  remote = flatpak_remote.flathub.name
}
