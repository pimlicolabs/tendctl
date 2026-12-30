file_line "journal_size" {
  path         = "/etc/systemd/journald.conf"
  line         = "SystemMaxUse=500M"
  regexp       = "^#?SystemMaxUse="
  insert_after = "^\\[Journal\\]"
}

systemd_service "journald" {
  name         = "systemd-journald"
  running      = true
  enabled      = false # systemd always starts it, so it has no [Install] section
  restarted_by = file_line.journal_size
}
