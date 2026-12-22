exec "bun" {
  command = "curl -fsSL https://bun.sh/install | bash"
  creates = "~/.bun/bin/bun"
  undo    = "rm -rf ~/.bun"
  user    = host.user
}
