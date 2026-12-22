apt_package "supervisor" {
  name = "supervisor"
}

systemd_service "supervisor" {
  name       = "supervisor"
  depends_on = [apt_package.supervisor]
}

supervisor_program "worker" {
  name        = "worker"
  command     = "/opt/app/bin/worker"
  environment = { QUEUE = "default" }
  settings    = { user = "www-data", stopwaitsecs = 30 }
  depends_on  = [systemd_service.supervisor]
}
