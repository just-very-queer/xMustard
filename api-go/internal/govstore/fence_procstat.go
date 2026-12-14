package govstore

import (
	"strconv"
	"strings"
)

// Platform-neutral parsers for the lease holder probes. They hold no build tag so the
// unit tests run on every platform, whichever probe the build links.

// parseProcStat parses one Linux /proc/<pid>/stat line into the process state (field 3)
// and its start time (field 22, clock ticks since boot). The comm field (2) is
// parenthesized and may itself contain spaces and ')', so the fields after it start at
// the last ')'. ok is false for a line that does not carry both.
func parseProcStat(line string) (state byte, start int64, ok bool) {
	end := strings.LastIndexByte(line, ')')
	if end < 0 {
		return 0, 0, false
	}
	fields := strings.Fields(line[end+1:])
	// fields[0] is field 3 (state); starttime is field 22, so fields[19].
	if len(fields) < 20 || len(fields[0]) != 1 {
		return 0, 0, false
	}
	start, err := strconv.ParseInt(fields[19], 10, 64)
	if err != nil || start <= 0 {
		return 0, 0, false
	}
	return fields[0][0], start, true
}

// procStateGone reports whether a Linux process state letter names a process that can
// never run again: Z (a zombie, killed but not yet reaped by its parent) and X or x
// (dead). kill(pid, 0) still succeeds for a zombie and its stat keeps the original start
// time, so without this a killed holder whose parent never waits for it would read as
// alive forever and its lease would never be reclaimed.
func procStateGone(state byte) bool {
	return state == 'Z' || state == 'X' || state == 'x'
}

// parseProcStatusThreads reads the Threads: line of a Linux /proc/<pid>/status. ok is
// false when the line is missing or not a positive count.
func parseProcStatusThreads(status string) (threads int, ok bool) {
	for _, line := range strings.Split(status, "\n") {
		rest, found := strings.CutPrefix(line, "Threads:")
		if !found {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(rest))
		if err != nil || n <= 0 {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

// zombieProcessGone reports whether a pid whose stat state is Z is a whole process that
// has exited, given its /proc/<pid>/status. Linux shows Z in /proc/<pid>/stat for a
// thread-group leader that exited (pthread_exit, a raw exit of the main thread) while
// other threads of the process still run: that process is alive and could still hold an
// open write. Only a zombie whose status counts one thread, the leader itself, is gone.
// An unreadable status proves nothing, so it is not gone (the holder is waited for).
func zombieProcessGone(status string, readable bool) bool {
	if !readable {
		return false
	}
	threads, ok := parseProcStatusThreads(status)
	return ok && threads == 1
}

// darwinSZOMB is <sys/proc.h>'s SZOMB: kinfo_proc's p_stat for a zombie.
const darwinSZOMB int8 = 5

// darwinStatGone reports whether a darwin p_stat names a process that can never run
// again (a zombie), the darwin counterpart of procStateGone.
func darwinStatGone(stat int8) bool { return stat == darwinSZOMB }

// initPidNamespace is how Linux names the initial pid namespace in /proc/self/ns/pid
// (PROC_PID_INIT_INO, 0xEFFFFFFC). A process outside it (a container) numbers its pids
// in a namespace of its own.
const initPidNamespace = "pid:[4026531836]"

// qualifyMachineID returns the installation identity a lease records. In the initial pid
// namespace it is the machine id, unchanged. Inside another pid namespace a pid is only
// meaningful within that namespace, so the namespace is part of the identity: two
// containers that share a data volume and a machine id (or, without one, a hostname)
// then compare as different installations, and neither probes the other's pid in its
// own namespace, where a live holder's number names nothing or someone else and would
// read as gone. A holder in another namespace is refused, never taken over. host stands
// in for a missing machine id, as the hostname fallback does.
func qualifyMachineID(machineID, pidNamespace, host string) string {
	if pidNamespace == "" || pidNamespace == initPidNamespace {
		return machineID
	}
	if machineID == "" {
		machineID = "host:" + host
	}
	return machineID + "/" + pidNamespace
}

// unknownPidNamespace is recorded in place of the pid namespace when /proc/self/ns/pid
// cannot be read (a masked or restricted /proc, some sandboxes). The asker cannot tell
// whether it shares a namespace with anyone, so the identity is qualified as namespaced
// and a holder carrying it is never probed by pid (pidNamespaceUnknown): it is refused,
// as a holder in another namespace is, never taken over.
const unknownPidNamespace = "pid:[unknown]"

// pidNamespaceUnknown reports whether an installation identity was recorded without a
// readable pid namespace. Two such identities compare equal as strings but may number
// their pids in different namespaces, so neither may probe the other's pid.
func pidNamespaceUnknown(machine string) bool {
	return strings.HasSuffix(machine, "/"+unknownPidNamespace)
}

// pidNamespaced reports whether an installation identity carries a pid namespace.
func pidNamespaced(machine string) bool { return strings.Contains(machine, "/pid:[") }
