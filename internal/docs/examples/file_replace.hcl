file_replace "apt_mirror" {
  path        = "/etc/apt/sources.list.d/ubuntu.sources"
  regexp      = "http://archive\\.ubuntu\\.com/ubuntu"
  replacement = "https://mirror.example.com/ubuntu"
}
