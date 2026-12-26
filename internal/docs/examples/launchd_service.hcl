file "rules" {
  path    = "/usr/local/etc/dnsmasq.conf"
  content = "address=/test/127.0.0.1\n"
}

launchd_service "dnsmasq" {
  name         = "dev.example.dnsmasq"
  plist        = <<-EOT
    <?xml version="1.0" encoding="UTF-8"?>
    <!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
    <plist version="1.0">
    <dict>
      <key>Label</key>
      <string>dev.example.dnsmasq</string>
      <key>ProgramArguments</key>
      <array>
        <string>/usr/local/sbin/dnsmasq</string>
        <string>--keep-in-foreground</string>
        <string>--conf-file=${file.rules.path}</string>
      </array>
      <key>KeepAlive</key>
      <true/>
    </dict>
    </plist>
  EOT
  restarted_by = file.rules # restart when the rules change
}
