provider "docker" {
  source  = "github.com/pimlicolabs/tend-providers/docker"
  version = "0.1.0"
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
