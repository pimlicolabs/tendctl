provider "docker" {
  source  = "github.com/pimlicolabs/tend-providers/docker"
  version = "0.1.0"
  sha256  = "e6e02b7cc1032803a8ead98b1d848a804ca45e066289021ede6fbaeac0297fcb"
}

docker_image "nginx" {
  name = "nginx:1.29"
}

# Built on the host, again whenever the checkout changes.
git_repo "app" {
  url  = "https://github.com/example/app.git"
  path = "/srv/src/app"
}

docker_image "app" {
  name         = "app:local"
  context      = git_repo.app.path
  triggered_by = [git_repo.app]
}
