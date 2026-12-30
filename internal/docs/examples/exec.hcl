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
  env     = { APP_TOKEN = ephemeral(env("APP_TOKEN")) }
}

exec "login" {
  unless  = "tailscale status --peers=false"
  command = "tailscale up --auth-key=file:/dev/stdin --timeout=60s"
  stdin   = ephemeral(env("TS_AUTHKEY"))
  undo    = "tailscale logout"
}
