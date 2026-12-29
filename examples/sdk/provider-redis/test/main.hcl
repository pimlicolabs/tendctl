provider "redis" {
  source = "../dist"
}

apt_package "redis" {
  name = "redis-server"
}

# A container runs no systemd, so a command starts the server.
exec "redis" {
  command    = "redis-server /etc/redis/redis.conf"
  unless     = "redis-cli ping"
  undo       = "redis-cli shutdown || true"
  depends_on = apt_package.redis
}

redis_user "app" {
  name       = "app"
  password   = "secret"
  keys       = ["app:*"]
  commands   = ["get", "set"]
  depends_on = exec.redis
}

file "limits" {
  path       = "/etc/redis/limits.lua"
  content    = file("../config/limits.lua")
  depends_on = apt_package.redis
}

redis_library "limits" {
  name       = "limits"
  file       = file.limits.path
  depends_on = exec.redis
}
