provider "docker" {}

docker_login "ghcr" {
  registry = "ghcr.io"
  username = "example"
  password = env("GHCR_TOKEN")
}

docker_image "api" {
  name       = "ghcr.io/example/api:1.4.0"
  depends_on = [docker_login.ghcr]
}
