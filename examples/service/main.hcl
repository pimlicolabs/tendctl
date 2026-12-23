# A small web service: python's HTTP server on port 8099, restarted whenever
# its page changes. Needs systemd, so test it on a real host, not tend test.

variable "page" {
  default = "Hello from tend.\n"
}

directory "www" {
  path = "/srv/hello"
}

file "page" {
  path    = "${directory.www.path}/index.html"
  content = var.page
}

systemd_service "hello" {
  name         = "hello"
  unit_file    = <<-EOT
    [Unit]
    Description=Hello page

    [Service]
    ExecStart=/usr/bin/python3 -m http.server 8099 --directory ${directory.www.path}
    DynamicUser=yes

    [Install]
    WantedBy=multi-user.target
  EOT
  triggered_by = [file.page]
}
