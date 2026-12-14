//go:build darwin

package govstore

import (
	"errors"

	"golang.org/x/sys/unix"
)

// platformStartMarker reports the darwin start marker of pid: microseconds since the
// epoch, from kinfo_proc's P_starttime. The unit is a platform detail: the marker is
// only ever compared on the host that wrote it.
func platformStartMarker(pid int) (int64, bool) {
	if pid <= 0 {
		return 0, false
	}
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(info.Proc.P_pid) != pid {
		return 0, false
	}
	start := info.Proc.P_starttime
	return start.Sec*1_000_000 + int64(start.Usec), true
}

// platformMachineID reports this installation's stable identity: darwin's kern.uuid
// (the same id `ioreg` and the hardware UUID surfaces). It is what a hostname change
// does not move.
func platformMachineID() string {
	out, err := unix.Sysctl("kern.uuid")
	if err != nil || out == "" {
		return ""
	}
	return out
}

// platformProcessGone reports whether pid is gone. A pid that no longer exists is
// certainly gone; a live pid whose start marker differs is a different process that
// reused the number, so the original holder is gone too. Any other error is unknown.
func platformProcessGone(pid int, startMarker int64) (gone, known bool) {
	if pid <= 0 {
		return true, true
	}
	if err := unix.Kill(pid, 0); err != nil {
		if errors.Is(err, unix.ESRCH) {
			return true, true
		}
		return false, false // EPERM and friends: the process exists, or we cannot tell
	}
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	ok := err == nil && int(info.Proc.P_pid) == pid
	if ok && darwinStatGone(info.Proc.P_stat) {
		// A zombie: killed, not yet reaped by its parent. kill(pid, 0) still succeeds and
		// the start marker still matches, but the process can never run again, so its
		// lease is as free as a vanished pid's.
		return true, true
	}
	if startMarker == 0 {
		// No marker was recorded, so pid reuse cannot be ruled out. The holder is alive
		// (it is waited for, never stolen), which is the safe answer.
		return false, true
	}
	if !ok {
		return false, false
	}
	start := info.Proc.P_starttime
	if current := start.Sec*1_000_000 + int64(start.Usec); current != startMarker {
		return true, true // pid reused: the holder we recorded is gone
	}
	return false, true
}
