package main

import (
	"crypto/sha256"
	"encoding/hex"
	"log"
	"net/http"
	"path/filepath"
	"strings"

	"xmustard/api-go/internal/budget"
	"xmustard/api-go/internal/mcpserver"
	"xmustard/api-go/internal/rustcore"
	"xmustard/api-go/internal/shims"
	"xmustard/api-go/internal/workspaceops"
)

// healthBudget is the /api/health "budget" block (PAR-OPS-01): per-component reserved
// and used memory, the heavy slot's owner and queue, the RSS watchdog and reclaim
// requests, the byte pool and child limit, Go GC and heap stats, the data-movement
// counters (PAR-EVAL-04), the resident Rust worker (WS-06B), the flows builds the
// supervisor ran (C-FLOWS), plus the API's own body admission.
type healthBudget struct {
	budget.Snapshot
	CoreWorker          rustcore.WorkerHealth    `json:"core_worker"`
	FlowsBuilds         rustcore.FlowsBuildStats `json:"flows_builds"`
	RequestBodyCapBytes int64                    `json:"request_body_cap_bytes"`
	CaptureBodyCapBytes int64                    `json:"capture_body_cap_bytes"`
	InFlightBodies      slotStatus               `json:"in_flight_bodies"`
	Shims               shimHealth               `json:"shims"`
}

type shimHealth struct {
	shims.Summary
	Available bool   `json:"available"`
	Error     string `json:"error,omitempty"`
}

type slotStatus struct {
	Cap   int `json:"cap"`
	InUse int `json:"in_use"`
}

// publicBudget is what a caller without the full view sees: the static gate and soft
// ceiling, and nothing about activity.
type publicBudget struct {
	Version          int    `json:"version"`
	GateBytes        int64  `json:"gate_bytes"`
	SoftCeilingBytes int64  `json:"soft_ceiling_bytes"`
	Detail           string `json:"detail"`
}

// dataDirID identifies the configured data directory without exposing its path.
func dataDirID(dir string) string {
	path, err := canonicalDataDir(dir)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256([]byte(filepath.Clean(path)))
	return hex.EncodeToString(sum[:])
}

// healthResponse keeps liveness public. Its auth block exposes no credential values and
// data_dir_id fingerprints the data directory without its path; the full budget view
// exposes host-wide activity and is limited to unscoped operators.
func healthResponse(r *http.Request) map[string]any {
	c := configOf(r)
	full, detail := healthBudgetView(r)
	body := map[string]any{"status": "ok", "service": "api-go", "auth": healthAuthState(c), "data_dir_id": dataDirID(c.dataDir)}
	// the governance store's startup check (WS-58), once the daemon ran it
	store := workspaceops.MemoryStoreHealth(c.dataDir)
	if !full {
		body["transient_pool"] = map[string]any{"max": budget.TransientBytes.Max()}
		body["children"] = map[string]any{"cap": budget.Children.Cap()}
		body["budget"] = publicBudget{Version: 1, GateBytes: budget.GateBytes, SoftCeilingBytes: budget.Gov.SoftCeiling(), Detail: detail}
		if store.Status != "" {
			body["store"] = store.Public()
		}
		return body
	}
	if store.Status != "" {
		body["store"] = store
	}
	// admission counters (bench/diagnostics): bytes xMustard reserved, not RSS
	body["transient_pool"] = map[string]any{"max": budget.TransientBytes.Max(), "in_use": budget.TransientBytes.InUse(), "peak": budget.TransientBytes.Peak()}
	body["children"] = map[string]any{"cap": budget.Children.Cap(), "in_use": budget.Children.InUse(), "peak": budget.Children.Peak()}
	body["budget"] = healthBudgetBlock(c)
	// the /mcp endpoint's per-tool and per-client counters are activity too
	body["mcp_usage"] = mcpserver.Usage()
	body["hook_usage"] = hookUsage() // the Claude Code hook service (WS-23)
	return body
}

func healthAuthState(c config) map[string]any {
	mode := c.authMode
	configured := workspaceops.HasAuthConfigured(c.dataDir)
	return map[string]any{
		"mode":                   mode,
		"credentials_configured": configured,
		"required":               mode == "required" || (mode != "off" && configured),
	}
}

// healthBudgetView applies the auth middleware's rule (enforce when mode is required or
// credentials exist) to a route that middleware does not guard, then the operator rule
// above. detail says why a caller gets only the public view.
func healthBudgetView(r *http.Request) (full bool, detail string) {
	c := configOf(r)
	mode := c.authMode
	if mode == "off" {
		return true, ""
	}
	token := ""
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		token = strings.TrimPrefix(h, "Bearer ")
	}
	principal, configured := workspaceops.ResolveAuth(c.dataDir, token)
	switch {
	case principal == nil && (mode == "required" || configured):
		return false, "authentication is enforced: send an operator bearer token (admin, or another non-reader role with no workspace scope) for the full budget block"
	case principal == nil:
		return true, "" // auto mode with no credentials: the open loopback default
	case principal.PresenceOnly:
		return false, "a presence-only token is accepted only at the xmustard-ops prompt, never as a bearer token"
	case len(principal.Workspaces) > 0:
		return false, "the full budget block shows host-wide activity, so a workspace-scoped token sees only the limits"
	case principal.ReadOnly():
		return false, "the full budget block shows host-wide activity, so a reader-only token sees only the limits"
	}
	return true, ""
}

var listHealthShims = shims.List

func healthBudgetBlock(c config) healthBudget {
	processes, err := listHealthShims()
	shimStatus := shimHealth{Available: err == nil}
	if err == nil {
		shimStatus.Summary = shims.Count(processes)
	} else {
		shimStatus.Error = err.Error()
	}
	return healthBudget{
		Snapshot:            budget.Status(),
		CoreWorker:          rustcore.CoreWorkerHealth(),
		FlowsBuilds:         rustcore.FlowsBuilds(),
		RequestBodyCapBytes: c.limits.ordinary,
		CaptureBodyCapBytes: c.limits.capture,
		InFlightBodies:      slotStatus{Cap: cap(c.limits.slots), InUse: len(c.limits.slots)},
		Shims:               shimStatus,
	}
}

// applyRuntimeHygiene sets the Go soft memory limit to the daemon's line, with the GOGC
// floor, unless GOMEMLIMIT was given (PAR-RT-05).
func applyRuntimeHygiene() {
	source, limit := budget.ApplyMemoryLimit()
	s := budget.Status()
	log.Printf("memory: Go soft limit %d bytes (%s, GOGC floor %d%%); transient pool %d bytes; heavy slot wait %d ms; tree soft ceiling %d bytes (%s)",
		limit, source, s.Runtime.GOGCFloorPercent, s.TransientPool.Max, s.HeavySlot.WaitBoundMS, s.SoftCeilingBytes, s.Watchdog.Last.Basis)
}
