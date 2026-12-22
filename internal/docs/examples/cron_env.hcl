apt_package "cron" {
  name = "cron"
}

cron_env "mailto" {
  user       = "root"
  name       = "MAILTO"
  value      = "ops@example.com"
  depends_on = [apt_package.cron]
}
