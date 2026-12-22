apt_package "cron" {
  name = "cron"
}

cron_job "backup" {
  name       = "backup"
  user       = "root"
  schedule   = "30 2 * * *"
  command    = "/usr/local/bin/backup"
  depends_on = [apt_package.cron]
}
