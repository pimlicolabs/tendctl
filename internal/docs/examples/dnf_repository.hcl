dnf_repository "docker" {
  name = "docker-ce"
  url  = "https://download.docker.com/linux/centos/$releasever/$basearch/stable"
  key  = file("docker.asc")
}

dnf_package "docker" {
  name       = "docker-ce"
  depends_on = [dnf_repository.docker]
}
