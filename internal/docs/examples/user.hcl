user "deploy" {
  name  = "deploy"
  home  = "/home/deploy"
  shell = "/bin/bash"
}

directory "deploy_home" {
  path  = user.deploy.home
  owner = user.deploy.name
  group = user.deploy.name
  mode  = "0750"
}
