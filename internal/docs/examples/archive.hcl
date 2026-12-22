download "node" {
  url    = "https://nodejs.org/dist/v22.12.0/node-v22.12.0-linux-x64.tar.xz"
  path   = "/var/cache/node-v22.12.0.tar.xz"
  sha256 = "22982235e1b71fa8850f82edd09cdae7e3f32df1764a9ec298c72d25ef2c164f"
}

archive "node" {
  path             = "/opt/node"
  source           = download.node.path
  sha256           = download.node.sha256
  strip_components = 1
}

symlink "node" {
  path   = "/usr/local/bin/node"
  target = "${archive.node.path}/bin/node"
}
