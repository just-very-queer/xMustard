//go:build linux

package govstore

import (
	"errors"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// platformStartMarker reports the linux start marker of pid: clock ticks since boot,
// from field 22 of /proc/<pid>/stat. The unit is a platform detail: the marker is only
// ever compared on the host that wrote it.
func platformStartMarker(pid int) (int64, bool) {
	_, start, ok := readProcStat(pid)
	return start, ok
}

// readProcStat reads pid's state and start marker from /proc/<pid>/stat.
func readProcStat(pid int) (state byte, start int64, ok bool) {
	if pid <= 0 {
		return 0, 0, false
	}
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, 0, false
	}
	return parseProcStat(string(data))
}

// readProcStatus reads /proc/<pid>/status; readable is false when it cannot be read.
func readProcStatus(pid int) (status string, readable bool) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return "", false
	}
	return string(data), true
}

// procStatOf and procStatusOf are the /proc readers platformProcessGone consults. They are
// variables only so a test can stand in a state the kernel will not produce on demand (a
// zombie leader whose other threads still run).
var (
	procStatOf   = readProcStat
	procStatusOf = readProcStatus
)

// platformMachineID reports this installation's stable identity: /etc/machine-id when
// present, else the `machine-id` file some images use, else "". It is what a hostname
// change does not move. Outside the initial pid namespace (a container) it also carries
// the pid namespace (qualifyMachineID), because a pid is only meaningful inside the
// namespace that numbered it. When the namespace cannot be read it carries
// unknownPidNamespace, never the bare machine id.
func platformMachineID() string {
	id := ""
	for _, p := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
		if b, err := os.ReadFile(p); err == nil {
			if id = strings.TrimSpace(string(b)); id != "" {
				break
			}
		}
	}
	ns, err := os.Readlink("/proc/self/ns/pid")
	if err != nil || ns == "" {
		// Unknown is not the initial namespace: fail safe, so no holder recorded under
		// this identity is ever probed by pid (pidNamespaceUnknown) and taken over.
		ns = unknownPidNamespace
	}
	host, _ := os.Hostname()
	return qualifyMachineID(id, ns, host)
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
	state, current, ok := procStatOf(pid)
	if ok && procStateGone(state) && (state != 'Z' || zombieProcessGone(procStatusOf(pid))) {
		// A zombie: killed, not yet reaped by its parent. kill(pid, 0) still succeeds and
		// the start marker still matches, but the process can never run again, so its
		// lease is as free as a vanished pid's. The pid cannot be reused while the zombie
		// exists, so this is the recorded holder, or a reuse that is gone as well. Z alone
		// is not that proof: a thread-group leader that exited while its other threads run
		// also reads Z, so the status must count the leader as the only thread left
		// (zombieProcessGone). Such a process falls through to the checks below and,
		// alive by its marker, is waited for.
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
	if current != startMarker {
		return true, true // pid reused: the holder we recorded is gone
	}
	return false, true
}
