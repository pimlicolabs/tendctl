mount "data" {
  path    = "/srv/data"
  source  = "LABEL=data"
  fstype  = "ext4"
  options = ["noatime", "nofail"]
  passno  = 2
}

mount "scratch" {
  path    = "/srv/scratch"
  source  = "tmpfs"
  fstype  = "tmpfs"
  options = ["size=1G", "mode=1777"]
}
