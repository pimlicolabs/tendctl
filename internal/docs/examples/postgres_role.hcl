provider "postgres" {
  source  = "github.com/pimlicolabs/tend-providers/postgres"
  version = "0.1.0"
  sha256  = "e6e02b7cc1032803a8ead98b1d848a804ca45e066289021ede6fbaeac0297fcb"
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
