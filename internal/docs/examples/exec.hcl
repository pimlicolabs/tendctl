exec "bun" {
  command = "curl -fsSL https://bun.sh/install | bash"
  creates = "~/.bun/bin/bun"
  undo    = "rm -rf ~/.bun"
  user    = host.user
}

exec "app_setup" {
  command = file("setup.sh")
  creates = "/var/lib/app/ready"
  undo    = "rm -rf /var/lib/app"
}
