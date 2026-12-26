# Uninstall what no resource declares, but for the versions of Python and the
# packages from one tap. With no arguments, the plan only lists it.
homebrew "mac" {
  purge_unmanaged = true
  purge_exclude   = ["python@*", "user/repo", "user/repo/*"]
}
