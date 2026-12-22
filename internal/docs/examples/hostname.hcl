hostname "host" {
  name = "web1.example.com"
}

hosts_entry "self" {
  address = "127.0.1.1"
  names   = [hostname.host.name, "web1"]
}
