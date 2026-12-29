provider "postgres" {
  source  = "github.com/pimlicolabs/tend-providers/postgres"
  version = "0.1.0"
}

postgres_role "readers" {
  name  = "readers"
  login = false
}

postgres_role "app" {
  name      = "app"
  password  = env("APP_DB_PASSWORD")
  member_of = [postgres_role.readers.name]
}
