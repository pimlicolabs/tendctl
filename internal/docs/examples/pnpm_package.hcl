npm_package "pnpm" {
  name          = "pnpm"
  build_scripts = true
}

pnpm_package "biome" {
  user       = host.user
  name       = "@biomejs/biome"
  depends_on = [npm_package.pnpm]
}
