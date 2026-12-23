provider "docker" {}

docker_volume "pgdata" {
  name = "pgdata"

  lifecycle {
    on_remove = "forget" # keep the data when this leaves the config
  }
}
