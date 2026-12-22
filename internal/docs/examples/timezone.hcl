apt_package "tzdata" {
  name = "tzdata"
}

timezone "host" {
  zone       = "Europe/Amsterdam"
  depends_on = [apt_package.tzdata]
}
