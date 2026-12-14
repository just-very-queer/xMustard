package govstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// Governance write leases and their fencing tokens (WS-N6, PAR-GOV-17).
//
// Every governance mutation runs in one SQLite transaction under BEGIN IMMEDIATE, so
// two writers never interleave inside a statement. What the transaction cannot see is
// whether the writer is still the live writer: a process a supervisor judged dead and
// replaced, then resumed, would still hold its connection and could commit a late
// write. A fencing token closes that. Taking the workspace's lease grants its next
// token, and every propose, verify, promote, supersede and retract asserts the token it
// was granted inside the same transaction as the mutation, so a token from a superseded
// generation is refused with a typed *StaleFenceError before anything is written.
//
// A lease is never taken over on wall-clock time alone, because elapsed time cannot
// tell a slow writer from a dead one. Takeover is granted only for a holder on this
// installation whose process is proven gone: its recorded pid no longer exists, names a
// zombie, or now names a different process by its start marker (pid reuse). "This
// installation" is the platform's machine identity (/etc/machine-id, darwin's kern.uuid)
// when both sides report one, so a hostname change does not turn a live holder into
// "another host"; a row written without one falls back to the hostname. A holder on
// another installation, or one whose process cannot be inspected, is unknown: it is
// refused with a typed *FenceHolderError, never taken over. Only the holder's own lease
// is ever cleared: a release whose token and holder no longer match is a no-op.
//
// Containers that share one data volume are the limit of that identity. Liveness is
// probed in the asker's own pid namespace, and two containers can share /etc/machine-id
// (or, without one, a hostname under --uts=host) while numbering their pids apart, so a
// live holder's pid could read as gone or as reused in the other container. The fence
// fails safe there rather than inventing a second identity: on Linux a process outside
// the initial pid namespace records its pid namespace with its machine identity
// (qualifyMachineID), so a holder in another namespace is "another host", refused and
// never taken over. A process that cannot read its own pid namespace records it as
// unknown, and a holder so recorded is refused the same way, even by an asker with the
// same identity string; re-entry there needs the same pid and an equal non-zero start
// marker, since two such containers can both run as pid 1 with no marker. The cost is availability, not safety: a holder that died inside a
// container that is then recreated (a new pid namespace) is not reclaimed automatically,
// and its lease needs `xmustard-ops store lease-clear`, as any holder on another
// installation does. Run one container per data volume, or give each container its own
// machine id. Even a wrong takeover could not double-write, because a token is asserted
// under BEGIN IMMEDIATE in the mutation's own transaction: the displaced live holder
// would get a StaleFence 409, safe and retryable.
//
// One row per workspace is enough: every governance entry belongs to exactly one
// workspace, and writers of different workspaces never race over the same entry. The
// token lives on that row and only ever grows, so a number is never reissued, across
// releases and restarts.
//
// write_fence_audit records decisions only: a lease taken over from a holder proven gone,
// a takeover or fenced write refused, and a grant that ended a material wait (a second or
// more, fenceGrantAuditWait) for a live holder: the winner of a contested take. A
// routine grant and release is not logged, nor is a grant after a short collision,
// because neither is a decision and one row per write would grow without bound; the
// lease row itself is the current state. Nothing is added to an event's provenance on
// this path: the wire shape of events, /context/active provenance and the history does
// not change. A caller that wants the generation on the event passes an explicit
// Actor.Fence, which is the opt-in for it.

// Fence errors.
var (
	// ErrNoFence: a mutation was asked to assert a fence and none was presented.
	ErrNoFence = errors.New("govstore: fencing token required")
	// ErrFenceHeld: the workspace lease is held by a process that cannot be shown to be
	// gone, so it cannot be reclaimed.
	ErrFenceHeld = errors.New("govstore: write lease is held")
)

// StaleFenceError reports a mutation presented with a token that a later grant
// superseded.
type StaleFenceError struct {
	WorkspaceID string
	// Presented is the token the caller held; Granted is the workspace's current token.
	Presented int64
	Granted   int64
	// Holder is who holds the current lease, when the row says.
	Holder string
}

func (e *StaleFenceError) Error() string {
	return fmt.Sprintf("govstore: fencing token %d of workspace %s was superseded by token %d (holder %q): "+
		"take a fresh lease before writing", e.Presented, e.WorkspaceID, e.Granted, e.Holder)
}

// Is makes errors.Is(err, ErrConflict) true: HTTP and MCP already answer a lost
// compare-and-set as 409, which is the right class for a lost lease.
func (e *StaleFenceError) Is(target error) bool { return target == ErrConflict }

// FenceHolderError reports a lease that could not be taken over because its holder
// could not be proven gone.
type FenceHolderError struct {
	WorkspaceID string
	Token       int64
	Holder      string
	Host        string
	PID         int
	// Reason is a closed phrase: "holder alive", "holder on another host",
	// "holder unreadable", "waited for the holder" or "caller cancelled" (the asker's
	// context was cancelled while it waited: not a lease decision, and not audited).
	Reason string
}

func (e *FenceHolderError) Error() string {
	return fmt.Sprintf("govstore: cannot take over write lease %d of workspace %s held by %q on %s (pid %d): %s",
		e.Token, e.WorkspaceID, e.Holder, e.Host, e.PID, e.Reason)
}

// Is makes errors.Is(err, ErrFenceHeld) true.
func (e *FenceHolderError) Is(target error) bool { return target == ErrFenceHeld }

// Fence is a held governance write lease. The tags match the snake_case its siblings
// (FenceAudit, WriteLeaseInfo) use, so `xmustard-ops store lease-clear` emits one shape.
type Fence struct {
	WorkspaceID string `json:"workspace_id"`
	Token       int64  `json:"token"`
	Holder      string `json:"holder,omitempty"`
	PID         int    `json:"pid,omitempty"`
	Host        string `json:"host,omitempty"`
	// Machine is the installation identity the holder was recorded under, when the
	// platform reports a stable one (/etc/machine-id on Linux, qualified by the pid
	// namespace outside the initial one; kern.uuid on darwin). It is what a hostname
	// change does not move, so a holder on this installation stays recognisable after a
	// rename.
	Machine string `json:"machine,omitempty"`
	// StartMarker is the holder process's start marker; 0 when the platform could not
	// report one, which makes a later liveness proof unavailable for that holder.
	StartMarker int64 `json:"start_marker,omitempty"`
	// AcquiredAt is when this token was granted (canonical UTC).
	AcquiredAt string `json:"acquired_at,omitempty"`
}

// FenceAudit is one recorded lease decision. Holder, Token, PID and Host name the process
// the decision was about: the new holder of a reclaim or a contested grant, and the
// refused asker of a refusal (with the token it presented, 0 for an acquisition).
// PriorHolder and PriorToken are the lease as it stood: the reclaimed holder, or the
// lease the asker was refused against.
type FenceAudit struct {
	Seq         int64  `json:"seq"`
	WorkspaceID string `json:"workspace_id"`
	At          string `json:"at"`
	Outcome     string `json:"outcome"`
	Holder      string `json:"holder,omitempty"`
	Token       int64  `json:"token"`
	PriorHolder string `json:"prior_holder,omitempty"`
	PriorToken  int64  `json:"prior_token,omitempty"`
	PID         int    `json:"pid,omitempty"`
	Host        string `json:"host,omitempty"`
	Detail      string `json:"detail,omitempty"`
}

// Lease decisions, as audited. A proven-gone takeover, a refusal, and a grant that a
// live holder had to be refused for are decisions; a routine grant and release is state,
// and recording one per write would grow an append-only table forever.
const (
	FenceReclaimed = "reclaimed"
	FenceRefused   = "refused"
	// FenceGranted is the winner of a contested take: a grant that followed a wait of at
	// least fenceGrantAuditWait for a live holder. It names who won and the token it won
	// under.
	FenceGranted = "granted"
)

// FenceHolder is the process identity a lease records. The start marker is what
// survives pid reuse, so a later acquirer can tell the writer that took the pid from a
// different process that merely reused its number. Machine is the installation identity
// (stable across hostname changes), compared before Host.
type FenceHolder struct {
	PID         int
	Host        string
	Machine     string
	StartMarker int64
	// ProvenGone, when set, is consulted before the platform probe: it reports whether a
	// recorded holder pid (identified by its startMarker) is certainly gone. A supervisor
	// that reaped its own writers can state the fact instead of asking the kernel.
	// known=false falls through to the platform.
	ProvenGone func(pid int, startMarker int64) (gone, known bool)
}

// CurrentProcessFence identifies this process as a lease holder.
func CurrentProcessFence() FenceHolder {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown"
	}
	pid := os.Getpid()
	start, _ := platformStartMarker(pid)
	return FenceHolder{PID: pid, Host: host, Machine: platformMachineID(), StartMarker: start}
}

// HolderName is the display identity a lease records for h: "<host>:<pid>". It names
// the process, not a principal; the principal of a write is already on the event.
func (h FenceHolder) HolderName() string {
	return fmt.Sprintf("%s:%d", h.Host, h.PID)
}

// --- the lease row -------------------------------------------------------------------

// leaseRow is the current lease of one workspace.
type leaseRow struct {
	token       int64
	holder      string
	pid         int64
	startMarker int64
	host        string
	machine     string
	acquiredAt  string
	updatedAt   string
}

// readLease reads the workspace's lease row, creating it (token 1, free) when absent.
// The insert is ON CONFLICT DO NOTHING so two processes racing a first acquisition both
// leave one row and read the same token.
func (t *txn) readLease(ctx context.Context, workspaceID string) (leaseRow, error) {
	if err := validID("workspace", workspaceID); err != nil {
		return leaseRow{}, err
	}
	if _, err := t.exec(ctx, `INSERT INTO write_leases (workspace_id, token, updated_at) VALUES (?, 1, ?)
		ON CONFLICT (workspace_id) DO NOTHING`, workspaceID, t.nowText()); err != nil {
		return leaseRow{}, err
	}
	var l leaseRow
	var pid, marker sql.NullInt64
	var acquired sql.NullString
	err := t.queryRow(ctx, `SELECT token, holder, pid, start_marker, host, machine, acquired_at, updated_at
		FROM write_leases WHERE workspace_id = ?`, workspaceID).
		Scan(&l.token, &l.holder, &pid, &marker, &l.host, &l.machine, &acquired, &l.updatedAt)
	if err != nil {
		return leaseRow{}, err
	}
	l.pid, l.startMarker, l.acquiredAt = pid.Int64, marker.Int64, acquired.String
	return l, nil
}

// auditLease appends one lease decision. The audit is append-only (the schema refuses
// UPDATE, DELETE and REPLACE), so a committed decision is a fact of record.
func (t *txn) auditLease(ctx context.Context, workspaceID, outcome string, prior leaseRow, holder string, token int64,
	pid int, host, detail string) error {
	_, err := t.exec(ctx, `INSERT INTO write_fence_audit (workspace_id, at, outcome, holder, token, prior_holder,
		prior_token, pid, host, detail) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		workspaceID, t.nowText(), outcome, holder, token, prior.holder, prior.token, nullInt(pid), host, detail)
	if err != nil {
		return fmt.Errorf("audit write lease %s: %w", outcome, err)
	}
	return nil
}

// assertFence checks that f is the workspace's current lease. A free lease (holder "")
// and a fence that names no holder never match: a token alone is granted, never
// assumed, so a synthesized Fence{Token: N} cannot write against a released lease.
func (t *txn) assertFence(ctx context.Context, f *Fence) error {
	if f == nil {
		return fmt.Errorf("%w: no lease presented", ErrNoFence)
	}
	if strings.TrimSpace(f.Holder) == "" {
		return &StaleFenceError{WorkspaceID: f.WorkspaceID, Presented: f.Token, Granted: 0}
	}
	l, err := t.readLease(ctx, f.WorkspaceID)
	if err != nil {
		return err
	}
	if l.holder == "" {
		return &StaleFenceError{WorkspaceID: f.WorkspaceID, Presented: f.Token, Granted: l.token}
	}
	if l.token != f.Token || l.holder != f.Holder {
		return &StaleFenceError{WorkspaceID: f.WorkspaceID, Presented: f.Token, Granted: l.token, Holder: l.holder}
	}
	return nil
}

// assertActorFence enforces the lease a mutation runs under: the write transaction's
// own fence (WithWriteFence), unless the actor carries one of its own. No fence at all
// is a no-op, so a caller that does not use leases writes exactly what it wrote before.
func (t *txn) assertActorFence(ctx context.Context, actor Actor) error {
	f := actor.Fence
	if f == nil {
		f = t.writeFence
	}
	if f == nil {
		return nil
	}
	return t.assertFence(ctx, f)
}

// grantFence writes a new token for holder, replacing the lease l. A takeover from
// another holder is a decision and is audited; a first grant on a free workspace is not,
// so the routine write path does not grow the audit by a row per write. A free lease
// grants the token the row already holds (1 for a new workspace); taking over a held one
// advances it, so a token is never reissued.
func (t *txn) grantFence(ctx context.Context, workspaceID string, holder FenceHolder, l leaseRow, takeover bool, detail string) (Fence, error) {
	token := l.token
	if takeover {
		token = l.token + 1
	}
	now := t.nowText()
	if _, err := t.exec(ctx, `UPDATE write_leases SET token = ?, holder = ?, pid = ?, start_marker = ?, host = ?, machine = ?,
		acquired_at = ?, updated_at = ? WHERE workspace_id = ?`,
		token, holder.HolderName(), nullInt(holder.PID), nullInt64(holder.StartMarker), holder.Host, holder.Machine,
		now, now, workspaceID); err != nil {
		return Fence{}, fmt.Errorf("grant write lease %s: %w", workspaceID, err)
	}
	// Only a takeover is a decision: a first grant from free adds nothing the lease row
	// does not already say, and a row per write would never be pruned (the audit is
	// append-only and no retention step knows it).
	if takeover {
		if err := t.auditLease(ctx, workspaceID, FenceReclaimed, l, holder.HolderName(), token, holder.PID, holder.Host, detail); err != nil {
			return Fence{}, err
		}
	}
	return Fence{WorkspaceID: workspaceID, Token: token, Holder: holder.HolderName(), PID: holder.PID, Host: holder.Host,
		Machine: holder.Machine, StartMarker: holder.StartMarker, AcquiredAt: now}, nil
}

// takeFence grants the workspace's next token to holder. It refuses (without writing)
// when another live holder must be waited for, and reclaims a lease whose holder is
// proven gone.
func (t *txn) takeFence(ctx context.Context, workspaceID string, holder FenceHolder) (Fence, error) {
	if err := validID("workspace", workspaceID); err != nil {
		return Fence{}, err
	}
	if holder.PID <= 0 || holder.Host == "" {
		return Fence{}, fmt.Errorf("%w: holder identity is required", ErrInvalid)
	}
	l, err := t.readLease(ctx, workspaceID)
	if err != nil {
		return Fence{}, err
	}
	switch {
	case l.holder == "":
		return t.grantFence(ctx, workspaceID, holder, l, false, "free")
	case isSameProcess(l, holder):
		// This process already holds the lease (a re-entrant or repeated take).
		return Fence{WorkspaceID: workspaceID, Token: l.token, Holder: l.holder, PID: int(l.pid), Host: l.host,
			Machine: l.machine, StartMarker: l.startMarker, AcquiredAt: l.acquiredAt}, nil
	}
	gone, _, reason := holderGone(l, holder)
	if gone {
		return t.grantFence(ctx, workspaceID, holder, l, true, "reclaimed: "+reason)
	}
	// Never on a guess: a holder that is alive or whose liveness cannot be read is
	// waited for (AcquireWriteFenceBlocking) and then refused with the one reason phrase
	// that says which it was.
	return Fence{}, &FenceHolderError{WorkspaceID: workspaceID, Token: l.token, Holder: l.holder, Host: l.host,
		PID: int(l.pid), Reason: reason}
}

// holderGone reports whether the lease's current holder can be proven gone, whether the
// platform can tell, and a closed reason phrase.
//
// Identity is compared by installation first: Machine (when both the row and the asker
// report one) survives a hostname change, so a process on this installation stays
// recognisable after a rename, where a hostname comparison would answer "another host"
// forever and make the lease unreclaimable without an operator. A row written before the
// machine identity existed, or a platform that cannot report one, falls back to Host.
func holderGone(l leaseRow, asker FenceHolder) (gone, known bool, reason string) {
	if !sameInstallation(l, asker) {
		return false, false, "holder on another host"
	}
	// Either side recorded without a readable pid namespace may number its pids apart
	// from the other, though the identities compare equal: the holder's pid is not probed,
	// so it is refused as one on another installation and never taken over.
	if pidNamespaceUnknown(l.machine) || pidNamespaceUnknown(asker.Machine) {
		return false, false, "holder on another host"
	}
	if l.pid <= 0 {
		return false, false, "holder unreadable"
	}
	if asker.ProvenGone != nil {
		if gone, known := asker.ProvenGone(int(l.pid), l.startMarker); known {
			if gone {
				return true, true, "holder reaped"
			}
			return false, true, "holder alive"
		}
	}
	// A recorded start marker of 0 is not a reason to give up: pid liveness still tells
	// us whether the holder exists. Without the marker a reused pid can only read as
	// "alive", which waits instead of stealing, so this stays safe as well as available.
	gone, known = platformProcessGone(int(l.pid), l.startMarker)
	switch {
	case !known:
		return false, false, "holder unreadable"
	case gone:
		return true, true, "holder process is gone"
	default:
		return false, true, "holder alive"
	}
}

// sameInstallation reports whether the lease row and the asker are on the same machine.
// The installation identity wins when both sides have one; the hostname is the fallback
// for a row written before the machine identity was recorded.
func sameInstallation(l leaseRow, h FenceHolder) bool {
	if l.machine != "" && h.Machine != "" {
		return l.machine == h.Machine
	}
	// A side recorded inside a pid namespace of its own is never matched by hostname: its
	// pid means nothing to a process outside that namespace, so the fallback would let a
	// live holder's number read as gone.
	if pidNamespaced(l.machine) || pidNamespaced(h.Machine) {
		return false
	}
	return l.host == h.Host
}

// isSameProcess reports whether the lease row names this very process. Same installation
// and pid is the same writer even when neither side could report a start marker (both
// zero); two non-zero markers must match, because a different marker is pid reuse.
//
// An identity recorded without a readable pid namespace is the exception: two containers
// that share a data volume, a machine id and a masked /proc both record the same string,
// may both run the API as pid 1, and both read a start marker of 0. Pid and identity then
// cannot tell the second container from the first re-entering its own lease, so only two
// equal non-zero start markers on the same hostname prove re-entry there. The hostname
// is required as well because the identity does not carry it once a machine id is baked
// in: two such containers can match on pid and marker by coincidence (both start the API
// at the same tick after boot), and their hostnames are what still tells them apart.
// Without all three the asker is refused as one on another installation (holderGone), at
// the cost that such a process which lost its own release waits for itself until
// `xmustard-ops store lease-clear`.
func isSameProcess(l leaseRow, h FenceHolder) bool {
	if !sameInstallation(l, h) || l.pid != int64(h.PID) {
		return false
	}
	if pidNamespaceUnknown(l.machine) || pidNamespaceUnknown(h.Machine) {
		return l.host == h.Host && l.startMarker != 0 && l.startMarker == h.StartMarker
	}
	if l.startMarker == 0 && h.StartMarker == 0 {
		return true
	}
	return l.startMarker != 0 && l.startMarker == h.StartMarker
}

// --- lease API -----------------------------------------------------------------------

// AcquireWriteFence grants the workspace's next fencing token to holder, or reports a
// typed refusal when the lease is held by a process that cannot be shown to be gone. It
// never waits; AcquireWriteFenceBlocking does. Its refusal is audited.
func (s *SQLStore) AcquireWriteFence(ctx context.Context, workspaceID string, holder FenceHolder) (Fence, error) {
	f, err := s.acquireFence(ctx, workspaceID, holder)
	if err != nil {
		s.auditFenceRefusal(ctx, workspaceID, askerOf(holder), err)
	}
	return f, err
}

// acquireFence is one un-audited acquisition attempt.
func (s *SQLStore) acquireFence(ctx context.Context, workspaceID string, holder FenceHolder) (Fence, error) {
	var out Fence
	err := s.Update(ctx, func(tx Tx) error {
		var err error
		out, err = tx.(*txn).takeFence(ctx, workspaceID, holder)
		return err
	})
	if err != nil {
		return Fence{}, err
	}
	return out, nil
}

// retryFencePoll is how long a waiting acquirer sleeps between attempts.
const retryFencePoll = 5 * time.Millisecond

// fenceGrantAuditWait is how long an acquirer must have waited for a live holder before
// the grant that ends the wait is recorded as a contested grant. Two processes writing
// one workspace at once collide on almost every write (the window is the other's whole
// transaction plus its release), and a row per collision would grow the append-only
// audit with ordinary traffic; a wait of a second or more is contention worth a record.
// It is the plan's default (WS-N6), a variable only so a test can drive both sides.
var fenceGrantAuditWait = time.Second

// fenceWaitHook, when set by a test, runs after each "holder alive" refusal of a
// blocking acquisition, before it sleeps: the signal that the waiter has observed the
// holder at least once. Nil in production.
var fenceWaitHook func(workspaceID string)

// AcquireWriteFenceBlocking waits for a lease held by a live process on this installation
// and reclaims one whose holder is proven gone at once. A holder on another installation,
// or one whose liveness cannot be read, is refused: guessing would risk a second live
// writer. It stops when ctx ends. A wait is not audited per poll, but its decision is: a
// refusal when the wait's deadline ends it (whether between polls or inside the
// acquisition itself, where BEGIN IMMEDIATE can block up to the busy timeout; a caller's
// cancellation is not a decision and is answered without a row), and a
// grant that followed a material wait (fenceGrantAuditWait or longer) for a live holder.
// That contested grant is the winner under real contention, so the audit names it as
// well as the loser; a grant after a short collision is ordinary traffic and is not
// recorded.
func (s *SQLStore) AcquireWriteFenceBlocking(ctx context.Context, workspaceID string, holder FenceHolder) (Fence, error) {
	var last *FenceHolderError
	var waitStart time.Time
	for {
		f, err := s.acquireFence(ctx, workspaceID, holder)
		if err == nil {
			if last != nil {
				if waited := s.opts.Now().Sub(waitStart); waited >= fenceGrantAuditWait {
					s.auditFenceGrant(ctx, workspaceID, f, waited)
				}
			}
			return f, nil
		}
		var held *FenceHolderError
		if !errors.As(err, &held) || held.Reason != "holder alive" {
			if fenceWaitEnded(ctx, err) {
				// A wait that ended inside the acquisition: the deadline or a disconnected
				// client cancelled a blocked BEGIN IMMEDIATE. That is not a server fault, so
				// it ends exactly as a wait between polls does (endFenceWait: a deadline is
				// the audited "waited for the holder", a caller's cancellation is not a
				// lease decision). Without an observed live holder, name the current one
				// when the lease row can be read.
				token, who, host, pid := int64(0), "", "", 0
				if last != nil {
					token, who, host, pid = last.Token, last.Holder, last.Host, last.PID
				} else if info, ierr := s.WriteLease(context.WithoutCancel(ctx), workspaceID); ierr == nil {
					token, who, host, pid = info.Token, info.Holder, info.Host, info.PID
				}
				return Fence{}, s.endFenceWait(ctx, workspaceID, holder, &FenceHolderError{WorkspaceID: workspaceID,
					Token: token, Holder: who, Host: host, PID: pid})
			}
			s.auditFenceRefusal(ctx, workspaceID, askerOf(holder), err)
			return Fence{}, err
		}
		if last == nil {
			waitStart = s.opts.Now()
		}
		last = held
		if fenceWaitHook != nil {
			fenceWaitHook(workspaceID)
		}
		select {
		case <-ctx.Done():
			return Fence{}, s.endFenceWait(ctx, workspaceID, holder, &FenceHolderError{WorkspaceID: workspaceID,
				Token: held.Token, Holder: held.Holder, Host: held.Host, PID: held.PID})
		case <-time.After(retryFencePoll):
		}
	}
}

// fenceWaitEnded reports whether err, an acquisition attempt's failure, is the wait
// ending rather than a lease decision: a context error, or a driver error (SQLite's
// "interrupted", or busy past the timeout) raised while ctx was ending, since the driver
// interrupts a blocked statement without wrapping the context's error. A
// *FenceHolderError is never that, even when ctx ended meanwhile: it is the decision
// takeFence made ("holder on another host", "holder unreadable"), which keeps its own
// reason and is audited as itself, not rewritten as "waited for the holder" or
// "caller cancelled".
func fenceWaitEnded(ctx context.Context, err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var decided *FenceHolderError
	return ctx.Err() != nil && !errors.As(err, &decided)
}

// endFenceWait finishes a wait that ctx ended. A deadline (the caller's wait budget, or
// a request deadline) is a lease decision: the asker waited for the holder and was
// refused, which is audited. A caller that cancelled (a client that disconnected, an
// MCP cancellation) made no lease decision: it stopped asking, so it is answered with
// the same typed 409 class under its own reason and leaves no row in the append-only
// audit.
func (s *SQLStore) endFenceWait(ctx context.Context, workspaceID string, asker FenceHolder, final *FenceHolderError) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		final.Reason = "caller cancelled"
		return final
	}
	final.Reason = "waited for the holder"
	s.auditFenceRefusal(ctx, workspaceID, askerOf(asker), final)
	return final
}

// auditFenceGrant records a grant that followed a material wait for a live holder: the
// winner of a contested take. A free grant is not a decision, but one that a rival had to
// wait out is: the plan's "one audited winner" is this row, naming the holder and the
// token it won under, beside the refusals that lost.
func (s *SQLStore) auditFenceGrant(ctx context.Context, workspaceID string, f Fence, waited time.Duration) {
	actx := context.WithoutCancel(ctx)
	_ = s.Update(actx, func(tx Tx) error {
		t := tx.(*txn)
		l, err := t.readLease(actx, workspaceID)
		if err != nil {
			return err
		}
		return t.auditLease(actx, workspaceID, FenceGranted, l, f.Holder, f.Token, f.PID, f.Host,
			fmt.Sprintf("granted after waiting %s for the holder", waited.Round(time.Millisecond)))
	})
}

// ReleaseWriteFence frees the workspace's lease when f still holds it. A release for a
// superseded token is a no-op: the caller already lost the race, and clearing the newer
// holder's lease would be the theft fencing prevents. A routine release is not a
// decision and is not audited; the advanced token in the lease row is what refuses the
// released token. Takeovers and refusals are the audited decisions.
func (s *SQLStore) ReleaseWriteFence(ctx context.Context, f Fence) error {
	return s.Update(ctx, func(tx Tx) error {
		t := tx.(*txn)
		l, err := t.readLease(ctx, f.WorkspaceID)
		if err != nil {
			return err
		}
		if l.token != f.Token || l.holder != f.Holder {
			return nil
		}
		_, err = t.exec(ctx, `UPDATE write_leases SET token = token + 1, holder = '', pid = NULL,
			start_marker = NULL, host = '', machine = '', acquired_at = NULL, updated_at = ? WHERE workspace_id = ? AND token = ?`,
			t.nowText(), f.WorkspaceID, f.Token)
		return err
	})
}

// CheckWriteFence reports whether f is still the workspace's current lease, on a
// read-only snapshot. A free lease (holder "") matches no fence.
func (s *SQLStore) CheckWriteFence(ctx context.Context, f Fence) error {
	return s.View(ctx, func(r Reader) error {
		var token int64
		var holder string
		err := r.(*reader).queryRow(ctx, `SELECT token, holder FROM write_leases WHERE workspace_id = ?`,
			f.WorkspaceID).Scan(&token, &holder)
		if err != nil {
			return err
		}
		if holder == "" || token != f.Token || holder != f.Holder {
			return &StaleFenceError{WorkspaceID: f.WorkspaceID, Presented: f.Token, Granted: token, Holder: holder}
		}
		return nil
	})
}

// ClearWriteFence is the operator's recovery for a lease stuck on a process that cannot
// be proven gone (another installation, or a holder whose process cannot be inspected). It
// advances the token and frees the row, so the stuck holder's next write is refused as
// stale, and records the reason in the audit as a refusal. It is not on the write path:
// only an operator CLI calls it, after deciding the holder is gone. An empty reason is
// refused, so the clearance is always on record.
func (s *SQLStore) ClearWriteFence(ctx context.Context, workspaceID, reason string) (Fence, error) {
	if err := validID("workspace", workspaceID); err != nil {
		return Fence{}, err
	}
	if strings.TrimSpace(reason) == "" {
		return Fence{}, fmt.Errorf("%w: clearing a write lease needs a reason", ErrInvalid)
	}
	var out Fence
	err := s.Update(ctx, func(tx Tx) error {
		t := tx.(*txn)
		l, err := t.readLease(ctx, workspaceID)
		if err != nil {
			return err
		}
		now := t.nowText()
		if _, err := t.exec(ctx, `UPDATE write_leases SET token = token + 1, holder = '', pid = NULL,
			start_marker = NULL, host = '', machine = '', acquired_at = NULL, updated_at = ? WHERE workspace_id = ?`,
			now, workspaceID); err != nil {
			return err
		}
		out = Fence{WorkspaceID: workspaceID, Token: l.token + 1}
		return t.auditLease(ctx, workspaceID, FenceRefused, l, l.holder, l.token+1, int(l.pid), l.host,
			"operator cleared: "+reason)
	})
	if err != nil {
		return Fence{}, err
	}
	return out, nil
}

// WriteLeaseInfo is the workspace's current lease: the token it will grant next, and the
// holder when one is held (empty when free).
type WriteLeaseInfo struct {
	WorkspaceID string `json:"workspace_id"`
	Token       int64  `json:"token"`
	Holder      string `json:"holder,omitempty"`
	PID         int    `json:"pid,omitempty"`
	Host        string `json:"host,omitempty"`
	Machine     string `json:"machine,omitempty"`
	AcquiredAt  string `json:"acquired_at,omitempty"`
}

// WriteLease reports the workspace's current lease row, or a zero token when it has never
// taken one. It reads on a snapshot and never creates the row.
func (s *SQLStore) WriteLease(ctx context.Context, workspaceID string) (WriteLeaseInfo, error) {
	if err := validID("workspace", workspaceID); err != nil {
		return WriteLeaseInfo{}, err
	}
	out := WriteLeaseInfo{WorkspaceID: workspaceID}
	err := s.View(ctx, func(r Reader) error {
		var pid sql.NullInt64
		var acquired sql.NullString
		err := r.(*reader).queryRow(ctx, `SELECT token, holder, pid, host, machine, acquired_at FROM write_leases
			WHERE workspace_id = ?`, workspaceID).Scan(&out.Token, &out.Holder, &pid, &out.Host, &out.Machine, &acquired)
		if errors.Is(err, ErrNotFound) {
			return nil // never leased: a zero token
		}
		if err != nil {
			return err
		}
		out.PID, out.AcquiredAt = int(pid.Int64), acquired.String
		return nil
	})
	return out, err
}

// WriteFenceAudit reads the workspace's lease decisions in seq order after after, at
// most limit, oldest first.
func (s *SQLStore) WriteFenceAudit(ctx context.Context, workspaceID string, after int64, limit int) ([]FenceAudit, error) {
	if err := validID("workspace", workspaceID); err != nil {
		return nil, err
	}
	var out []FenceAudit
	err := s.View(ctx, func(r Reader) error {
		rows, err := r.(*reader).query(ctx, `SELECT seq, workspace_id, at, outcome, holder, token, prior_holder,
			prior_token, coalesce(pid, 0), host, detail FROM write_fence_audit
			WHERE workspace_id = ? AND seq > ? ORDER BY seq LIMIT ?`, workspaceID, after, clampLimit(limit))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a FenceAudit
			if err := rows.Scan(&a.Seq, &a.WorkspaceID, &a.At, &a.Outcome, &a.Holder, &a.Token, &a.PriorHolder,
				&a.PriorToken, &a.PID, &a.Host, &a.Detail); err != nil {
				return err
			}
			out = append(out, a)
		}
		return rows.Err()
	})
	return out, err
}

// fenceAsker is who a refused lease decision refused: the process that asked, and the
// token it presented (0 for an acquisition, which presents none).
type fenceAsker struct {
	holder string
	token  int64
	pid    int
	host   string
}

// askerOf names an acquiring process as the asker of a refused acquisition.
func askerOf(h FenceHolder) fenceAsker {
	return fenceAsker{holder: h.HolderName(), pid: h.PID, host: h.Host}
}

// askerOfFence names a fenced writer as the asker of a refused write.
func askerOfFence(f Fence) fenceAsker {
	return fenceAsker{holder: f.Holder, token: f.Token, pid: f.PID, host: f.Host}
}

// auditFenceRefusal records a refused lease decision in its own committed transaction,
// so a refusal outlives the rolled-back write it refused. It never fails the caller. The
// row names the refused asker (holder, the token it presented, pid and host) and, as
// prior_holder and prior_token, the lease it was refused against.
func (s *SQLStore) auditFenceRefusal(ctx context.Context, workspaceID string, asker fenceAsker, refusal error) {
	var stale *StaleFenceError
	var held *FenceHolderError
	detail := ""
	switch {
	case errors.As(refusal, &stale):
		detail = fmt.Sprintf("stale token %d (current %d)", stale.Presented, stale.Granted)
	case errors.As(refusal, &held):
		detail = held.Reason
	default:
		return
	}
	// The refusal often arrives because ctx just expired, so the audit's own statements
	// run on a context that is not cancelled: passing the expired one would make every
	// read and insert fail and roll the decision back, leaving no record of it.
	actx := context.WithoutCancel(ctx)
	_ = s.Update(actx, func(tx Tx) error {
		t := tx.(*txn)
		l, err := t.readLease(actx, workspaceID)
		if err != nil {
			return err
		}
		return t.auditLease(actx, workspaceID, FenceRefused, l, asker.holder, asker.token, asker.pid, asker.host, detail)
	})
}

// nullInt renders a non-zero pid, NULL otherwise.
func nullInt(v int) any {
	if v == 0 {
		return nil
	}
	return v
}

// nullInt64 renders a non-zero marker, NULL otherwise.
func nullInt64(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}
