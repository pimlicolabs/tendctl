apt_package "ssh" {
  name = "openssh-client"
}

known_host "github" {
  hosts      = ["github.com"]
  keys       = ["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"]
  depends_on = [apt_package.ssh]
}
