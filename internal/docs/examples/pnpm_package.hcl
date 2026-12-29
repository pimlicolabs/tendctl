apt_package "npm" {
  name = "npm"
}

npm_package "pnpm" {
  name          = "pnpm"
  build_scripts = true
  depends_on    = [apt_package.npm]
}

pnpm_package "biome" {
  user       = host.user
  name       = "@biomejs/biome"
  depends_on = [npm_package.pnpm]
}
