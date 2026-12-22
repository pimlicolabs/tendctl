npm_package "pnpm" {
  name = "pnpm"
}

pnpm_package "biome" {
  user       = host.user
  name       = "@biomejs/biome"
  depends_on = [npm_package.pnpm]
}
