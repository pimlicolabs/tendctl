kernel_module "br_netfilter" {
  name = "br_netfilter"
}

sysctl "bridge_iptables" {
  key        = "net.bridge.bridge-nf-call-iptables"
  value      = 1
  depends_on = [kernel_module.br_netfilter]
}

kernel_module "no_floppy" {
  name   = "floppy"
  absent = true
}
