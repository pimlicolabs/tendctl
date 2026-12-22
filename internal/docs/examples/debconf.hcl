debconf "postfix_type" {
  package  = "postfix"
  question = "postfix/main_mailer_type"
  type     = "select"
  value    = "Local only"
}

apt_package "postfix" {
  name       = "postfix"
  depends_on = [debconf.postfix_type]
}
