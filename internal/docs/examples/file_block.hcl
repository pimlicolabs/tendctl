file_block "ssh_hardening" {
  path          = "/etc/ssh/sshd_config"
  insert_before = "^"
  content       = <<-EOT
    PasswordAuthentication no
    PermitRootLogin prohibit-password
  EOT
  validate      = "/usr/sbin/sshd -t -f %s"
}
