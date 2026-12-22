group "deploy" {
  name = "deploy"
  gid  = 1500
}

user "ci" {
  name   = "ci"
  groups = [group.deploy.name]
}
