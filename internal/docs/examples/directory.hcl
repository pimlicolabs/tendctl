directory "data" {
  path  = "/srv/data"
  owner = host.user
  mode  = "0750"

  lifecycle {
    on_remove = "forget" # never delete data
  }
}
