provider "docker" {}

docker_plugin "loki" {
  name  = "grafana/loki-docker-driver:3.6.0-${host.arch}"
  alias = "loki"
}
