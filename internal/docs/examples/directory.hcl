directory "data" {
  path  = "/srv/data"
  owner = host.user
  mode  = "0750"

  lifecycle {
    on_remove = "forget" # never delete data
  }
}

# Deleted with everything in it: the plan lists what is there.
directory "old_release" {
  path   = "/opt/app-1.0"
  absent = true
}
