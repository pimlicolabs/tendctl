provider "docker" {
  source  = "github.com/pimlicolabs/tendctl/docker"
  version = "0.1.0"
}

docker_network "app" {
  name   = "app"
  subnet = "10.20.0.0/24"
}
