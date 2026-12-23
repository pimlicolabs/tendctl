file "page" {
  path    = "/srv/index.html"
  content = "Hello from tend.\n"
}

systemd_service "hello" {
  name         = "hello"
  unit_file    = <<-EOT
    [Unit]
    Description=Hello page

    [Service]
    ExecStart=/usr/bin/python3 -m http.server 8099 --directory /srv
    DynamicUser=yes

    [Install]
    WantedBy=multi-user.target
  EOT
  triggered_by = [file.page] # restart when the page changes
}
