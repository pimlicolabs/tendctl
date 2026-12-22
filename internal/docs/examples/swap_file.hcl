swap_file "swap" {
  path = "/swapfile"
  size = "2G"
}

sysctl "swappiness" {
  key   = "vm.swappiness"
  value = 10
}
