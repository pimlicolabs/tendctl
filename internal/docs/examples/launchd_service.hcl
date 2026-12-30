file "rules" {
  path    = "/usr/local/etc/dnsmasq.conf"
  content = "address=/test/127.0.0.1\n"
}

# A daemon that launchd keeps running from boot on.
launchd_service "dnsmasq" {
  name = "dev.example.dnsmasq"
  plist = plistencode({
    Label            = "dev.example.dnsmasq"
    ProgramArguments = ["/usr/local/sbin/dnsmasq", "--keep-in-foreground", "--conf-file=${file.rules.path}"]
    KeepAlive        = true
  })
  restarted_by = file.rules # restart when the rules change
}

# A job of the login user, every day at 9:30.
launchd_service "notes" {
  name = "dev.example.notes"
  user = host.user
  plist = plistencode({
    Label                 = "dev.example.notes"
    ProgramArguments      = ["/usr/bin/rsync", "-a", "${host.home}/notes/", "${host.home}/notes-backup/"]
    StartCalendarInterval = { Hour = 9, Minute = 30 }
  })
}

# A job that an app installed: off, also after a boot.
launchd_service "updater" {
  name    = "com.example.updater"
  running = false
  enabled = false
}
