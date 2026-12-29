provider "docker" {
  source  = "github.com/pimlicolabs/tend-providers/docker"
  version = "0.1.0"
}

docker_plugin "loki" {
  name  = "grafana/loki-docker-driver:3.6.0-${host.arch}"
  alias = "loki"
}
