package resource

import "os/exec"

// start starts p. Linux takes all the groups of its credential.
func start(p *exec.Cmd) error { return p.Start() }
