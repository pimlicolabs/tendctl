group "all" {
  config = ["./base"]
}

group "web" {
  config = ["./web"]
  vars   = { port = 3000 }
}

host "web-1" {
  container = "web-1"
  groups    = ["web"]
}

host "web-2" {
  container = "web-2"
  groups    = ["web"]
}

host "db-1" {
  container = "db-1"
}
