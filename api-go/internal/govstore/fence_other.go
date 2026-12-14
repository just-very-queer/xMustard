//go:build !darwin && !linux

package govstore

// platformStartMarker cannot report a start marker off darwin and linux, so a lease
// taken there records none and a later takeover cannot be proven safe: the lease is
// still granted and enforced, and reclaim answers "holder unreadable" rather than
// guessing. xMustard's runtime targets are unix; this keeps the package building
// elsewhere.
func platformStartMarker(pid int) (int64, bool) { return 0, false }

// platformMachineID cannot report an installation identity off darwin and linux.
func platformMachineID() string { return "" }

// platformProcessGone cannot prove a process gone off darwin and linux.
func platformProcessGone(pid int, startMarker int64) (gone, known bool) { return false, false }
