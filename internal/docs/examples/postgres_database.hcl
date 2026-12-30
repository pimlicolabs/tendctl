provider "postgres" {
  source  = "github.com/pimlicolabs/tend-providers/postgres"
  version = "0.1.0"
  sha256  = "e6e02b7cc1032803a8ead98b1d848a804ca45e066289021ede6fbaeac0297fcb"
}

postgres_role "app" {
  name     = "app"
  password = env("APP_DB_PASSWORD")
}

postgres_database "app" {
  name     = "appdb"
  owner    = postgres_role.app.name
  encoding = "UTF8"
  locale   = "C.UTF-8"

  lifecycle {
    on_remove = "forget" # keep the data when this leaves the config
  }
}
