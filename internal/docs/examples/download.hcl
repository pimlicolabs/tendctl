download "jq" {
  url  = "https://github.com/jqlang/jq/releases/download/jq-1.7.1/jq-linux-${host.arch}"
  path = "/usr/local/bin/jq"
  mode = "0755"
}
