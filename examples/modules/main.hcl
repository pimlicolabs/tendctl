# Two sites from one module, for a server from another. It needs no systemd,
# so tend test can apply it.

module "web" {
  source = "./modules/web"
}

module "site" {
  source = "./modules/site"
  for_each = {
    blog = { upstream = "localhost:3000", aliases = ["www.blog.example.com"] }
    shop = { upstream = "localhost:3100", aliases = [] }
  }

  domain    = "${each.key}.example.com"
  upstream  = each.value.upstream
  aliases   = each.value.aliases
  sites_dir = module.web.sites_dir
  triggers  = [module.web.config]
}

file "index" {
  path    = "/etc/sites.txt"
  content = join("", [for site in module.site : "${site.url}\n"])
}
