provider "docker" {
  source  = "github.com/pimlicolabs/tend-providers/docker"
  version = "0.1.0"
  sha256  = "e6e02b7cc1032803a8ead98b1d848a804ca45e066289021ede6fbaeac0297fcb"
}

docker_network "app" {
  name   = "app"
  subnet = "10.20.0.0/24"
}
