provider "docker" {}

docker_network "app" {
  name   = "app"
  subnet = "10.20.0.0/24"
}
