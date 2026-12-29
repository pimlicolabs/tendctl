provider "docker" {
  source  = "github.com/pimlicolabs/tend-providers/docker"
  version = "0.1.0"
}

docker_volume "pgdata" {
  name = "pgdata"

  lifecycle {
    on_remove = "forget" # keep the data when this leaves the config
  }
}
