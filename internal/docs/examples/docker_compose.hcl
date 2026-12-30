provider "docker" {
  source  = "github.com/pimlicolabs/tend-providers/docker"
  version = "0.1.0"
  sha256  = "e6e02b7cc1032803a8ead98b1d848a804ca45e066289021ede6fbaeac0297fcb"
}

file "compose" {
  path    = "/srv/app/compose.yaml"
  content = file("compose.yaml")
}

docker_compose "app" {
  name = "app"
  file = file.compose.path
}
