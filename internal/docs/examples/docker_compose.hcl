provider "docker" {}

file "compose" {
  path    = "/srv/app/compose.yaml"
  content = file("compose.yaml")
}

docker_compose "app" {
  name = "app"
  file = file.compose.path
}
