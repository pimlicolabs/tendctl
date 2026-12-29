apt_package "supervisor" {
  name = "supervisor"
}

systemd_service "supervisor" {
  name       = "supervisor"
  running    = true
  depends_on = apt_package.supervisor
}

file "worker_conf" {
  path    = "/etc/worker.conf"
  content = "concurrency = 4\n"
}

supervisor_program "worker" {
  name        = "worker"
  command     = "/opt/app/bin/worker"
  environment = { QUEUE = "default" }
  settings    = { user = "www-data", stopwaitsecs = 30 }
  signaled_by = file.worker_conf # send it SIGHUP when the file changes
  depends_on  = systemd_service.supervisor
}
