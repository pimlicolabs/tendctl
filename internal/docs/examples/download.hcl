locals {
  tend_version = "v0.2.6"
}

download "tend" {
  url  = "https://github.com/pimlicolabs/tendctl/releases/download/${local.tend_version}/tend-linux-${host.arch}"
  path = "/usr/local/bin/tend"
  mode = "0755"
}
