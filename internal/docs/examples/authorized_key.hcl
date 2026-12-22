user "ada" {
  name = "ada"
  home = "/home/ada"
}

directory "ada" {
  path  = user.ada.home
  owner = user.ada.name
  group = user.ada.name
  mode  = "0750"
}

authorized_key "ada" {
  user       = user.ada.name
  key        = file("ada.pub")
  options    = ["restrict", "pty"]
  depends_on = [directory.ada]
}
