provider "docker" {
  source  = "github.com/pimlicolabs/tend-providers/docker"
  version = "0.1.0"
  sha256  = "e6e02b7cc1032803a8ead98b1d848a804ca45e066289021ede6fbaeac0297fcb"
}

docker_network "app" {
  name = "app"
}

docker_container "api" {
  name       = "api"
  image      = "ghcr.io/example/api:1.4.0"
  networks   = [docker_network.app.name]
  ports      = ["127.0.0.1:8080:8080"]
  env        = { LOG_LEVEL = "info" }
  secret_env = { DATABASE_URL = env("DATABASE_URL") }
  memory     = "512m"
}
