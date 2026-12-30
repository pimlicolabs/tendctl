provider "docker" {
  source  = "github.com/pimlicolabs/tend-providers/docker"
  version = "0.1.0"
  sha256  = "e6e02b7cc1032803a8ead98b1d848a804ca45e066289021ede6fbaeac0297fcb"
}

docker_login "ghcr" {
  registry = "ghcr.io"
  username = "example"
  password = env("GHCR_TOKEN")
}

docker_image "api" {
  name       = "ghcr.io/example/api:1.4.0"
  depends_on = [docker_login.ghcr]
}
