provider "postgres" {}

postgres_role "readers" {
  name  = "readers"
  login = false
}

postgres_role "app" {
  name      = "app"
  password  = env("APP_DB_PASSWORD")
  member_of = [postgres_role.readers.name]
}
