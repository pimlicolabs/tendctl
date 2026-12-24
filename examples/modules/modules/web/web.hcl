# Stands in for a web server that reads one config file: an exec puts it
# together from the files of the sites, again whenever one of them changes.

directory "web" {
  path = "/etc/web"
}

directory "sites" {
  path            = "${directory.web.path}/sites"
  purge_unmanaged = true
}

exec "config" {
  command = "find ${directory.sites.path} -type f -exec cat {} + > ${directory.web.path}/web.conf"
  creates = "${directory.web.path}/web.conf"
  undo    = "rm -f ${directory.web.path}/web.conf"
}

output "sites_dir" {
  description = "Put one file here for each site."
  value       = directory.sites.path
}

output "config" {
  description = "Puts the config together again when it is triggered."
  value       = exec.config
}
