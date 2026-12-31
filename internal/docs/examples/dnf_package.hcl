dnf_package "tools" {
  names = ["git", "jq", "tar"]
}

dnf_package "telnet" {
  name   = "telnet"
  absent = true
}
