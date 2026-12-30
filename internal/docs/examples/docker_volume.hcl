provider "docker" {
  source  = "github.com/pimlicolabs/tend-providers/docker"
  version = "0.1.0"
  sha256  = "e6e02b7cc1032803a8ead98b1d848a804ca45e066289021ede6fbaeac0297fcb"
}

docker_volume "pgdata" {
  name = "pgdata"

  lifecycle {
    on_remove = "forget" # keep the data when this leaves the config
  }
}
