provider "postgres" {
  source  = "github.com/pimlicolabs/tend-providers/postgres"
  version = "0.1.0"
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
