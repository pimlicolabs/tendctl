macos_default "dock_autohide" {
  domain   = "com.apple.dock"
  key      = "autohide"
  value    = true
  user     = host.user
  triggers = exec.restart_dock
}

# The Dock reads its settings when it starts, and macOS starts it again. It does
# not run while nobody is logged in.
exec "restart_dock" {
  command      = "killall Dock || true"
  unless       = "true" # only when triggered
  irreversible = true
}

# Without user it is the system's: a line on the login window.
macos_default "login_text" {
  domain = "com.apple.loginwindow"
  key    = "LoginwindowText"
  value  = "If found, call +31 20 555 0123"
}
