provider "docker" {
  source  = "github.com/pimlicolabs/tend-providers/docker"
  version = "0.1.0"
}

file "compose" {
  path    = "/srv/app/compose.yaml"
  content = file("compose.yaml")
}

docker_compose "app" {
  name = "app"
  file = file.compose.path
}
