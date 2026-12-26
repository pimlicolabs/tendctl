package resource

import (
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"
)

// starting is held while a process starts: tend can have the groups of another
// user then.
var starting sync.Mutex

// ownGroups are the groups that tend itself was started with.
var ownGroups = sync.OnceValues(os.Getgroups)

// start starts p, whose credential, if it has one, gives it the groups that a
// login of its user has. macOS keeps 16 for a process, and asks the directory
// about the others only when the process says whose they are, as initgroups does.
// Go calls setgroups, with which the 16 are all. So tend itself takes the groups
// for a moment, p inherits them, and setuid leaves them as they are. Root needs
// none of its groups meanwhile.
func start(p *exec.Cmd) (err error) {
	starting.Lock()
	defer starting.Unlock()
	// With Err its program was not found, and Start only says so.
	if p.Err != nil || p.SysProcAttr == nil || p.SysProcAttr.Credential == nil {
		return p.Start()
	}
	own, err := ownGroups()
	if err != nil {
		return fmt.Errorf("tend's own groups: %w", err)
	}
	cred := p.SysProcAttr.Credential
	if err := initGroups(cred.Groups, cred.Uid); err != nil {
		return err
	}
	defer func() {
		ids := make([]uint32, len(own))
		for i, g := range own {
			ids[i] = uint32(g)
		}
		if back := initGroups(ids, uint32(os.Getuid())); back != nil && err == nil {
			p.Process.Kill()
			p.Wait()
			err = back
		}
	}()
	cred.NoSetGroups = true
	return p.Start()
}

// initGroups gives this process the groups, at most 16, and has macOS look up the
// others of uid when they are asked for.
func initGroups(groups []uint32, uid uint32) error {
	var first unsafe.Pointer
	if len(groups) > 0 {
		first = unsafe.Pointer(&groups[0])
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_INITGROUPS, uintptr(len(groups)), uintptr(first), uintptr(uid)); errno != 0 {
		return os.NewSyscallError("initgroups", errno)
	}
	return nil
}
