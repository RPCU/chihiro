package main

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// stateDir is the pod's only writable folder (in memory), for what the tools
// remember during a session. Nothing in it can be run, see allowOnlyBinaries.
const stateDir = "/state"

// allowOnlyBinaries starts this program again as "terminal prompt" under a
// Landlock rule that everything it starts inherits and nobody can lift: only
// files below dir may be executed. A program copied into stateDir stays data.
func allowOnlyBinaries(dir, self string, args []string) error {
	// The rule applies to the calling thread and to what it executes.
	runtime.LockOSThread()

	const execute = uint64(unix.LANDLOCK_ACCESS_FS_EXECUTE)
	attr := unix.LandlockRulesetAttr{Handled_access_fs: execute}
	ruleset, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET,
		uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr.Handled_access_fs), 0)
	if errno != 0 {
		return fmt.Errorf("this server cannot lock the terminal down: %w", errno)
	}
	defer unix.Close(int(ruleset))

	parent, err := unix.Open(dir, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(parent)
	rule := unix.LandlockPathBeneathAttr{Allowed_access: execute, Parent_fd: int32(parent)}
	if _, _, errno = unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, ruleset,
		unix.LANDLOCK_RULE_PATH_BENEATH, uintptr(unsafe.Pointer(&rule)), 0, 0, 0); errno != 0 {
		return fmt.Errorf("landlock rule: %w", errno)
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	if _, _, errno = unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, ruleset, 0, 0); errno != 0 {
		return fmt.Errorf("landlock: %w", errno)
	}
	return errors.Join(errors.New("restart failed"), syscall.Exec(self, args, os.Environ()))
}
