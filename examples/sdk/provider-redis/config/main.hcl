provider "redis" {
  source = "../dist"
}

apt_package "redis" {
  name = "redis-server"
}

systemd_service "redis" {
  name       = "redis-server"
  running    = true
  depends_on = apt_package.redis
}

file "limits" {
  path       = "/etc/redis/limits.lua"
  content    = file("limits.lua")
  depends_on = apt_package.redis
}

redis_library "limits" {
  name       = "limits"
  file       = file.limits.path
  depends_on = systemd_service.redis
}

redis_user "app" {
  name       = "app"
  password   = env("APP_REDIS_PASSWORD")
  keys       = ["app:*"]
  commands   = ["expire", "fcall", "get", "incr", "set"]
  depends_on = systemd_service.redis
}
