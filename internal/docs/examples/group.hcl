group "deploy" {
  name = "deploy"
  gid  = 1500
}

group "teams" {
  names = ["editors", "reviewers"]
}

user "ci" {
  name   = "ci"
  groups = [group.deploy.name, group.teams["reviewers"].name]
}
