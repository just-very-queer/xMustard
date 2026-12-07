package workspaceops

import (
	"context"
	"encoding/json"
	"fmt"

	"xmustard/api-go/internal/rustcore"
)

// IsPlanOp reports whether op selects a plan read (WS-59f) rather than an occurrence
// list (WS-59d). Both refine the blast form, so the form check is the same; only the
// projection differs.
func IsPlanOp(op string) bool {
	for _, p := range PlanOps {
		if op == p {
			return true
		}
	}
	return false
}

// SymbolPlanCtx is impact op=rename|delete (WS-59f, PAR-IMP-09): a read-only refactor
// plan. op=rename returns {path, range, old, new} edits, one per place the old name
// occurs, each with its own provenance; op=delete returns {safe, blocking_refs}: whether
// the symbol may be removed without breaking a live reference, and the references that
// block it. A plan is labelled safe only when it is complete and every row is a bound
// edge, which today no index can guarantee, so a rename is labelled unsafe and a delete
// is safe only when nothing references the symbol. xMustard never applies an edit.
//
// params are the ImpactBlast parameters and must carry op=. new_name is rename's own
// argument. The cursor pages the plan's row list; it is signed over the symbol and the
// operation, so one call's cursor never continues another's.
func SymbolPlanCtx(ctx context.Context, dataDir, workspaceID, symbol string, params map[string]string) (json.RawMessage, error) {
	op := params["op"]
	if !IsPlanOp(op) {
		return nil, fmt.Errorf("op must be one of %v for a plan read: %w", PlanOps, ErrInvalidInput)
	}
	// A plan reads the reference table, not the graph, so it takes the occurrence set
	// of arguments: no walk argument reaches it, the cursor and offset pair is refused
	// while both are present, and the signed cursor is dropped before the core sees it.
	// new_name rides the same table (WS-59f) and reaches the core as --new-name.
	core, err := occurrenceCoreParams(params)
	if err != nil {
		return nil, err
	}
	flags, err := ImpactFlags(ImpactBlast, core)
	if err != nil {
		return nil, err
	}
	offset, err := DecodeOccurrenceCursor(workspaceID, symbol, op, params["cursor"])
	if err != nil {
		return nil, err
	}
	if offset > 0 {
		flags = append(flags, fmt.Sprintf("--offset=%d", offset))
	}
	ranking := occurrenceRanking(workspaceID, symbol, op)
	return indexedRead(ctx, dataDir, workspaceID, func(root string, read codeIndexRead) ([]byte, error) {
		args := []string{"plan"}
		args = append(append(append(args, read.flags()...), flags...), root, workspaceID, symbol)
		out, err := rustcore.RunSymbolgraph(ctx, args...)
		if err != nil {
			return nil, err
		}
		return signOccurrencePage(out, ranking)
	})
}

// ReconcilePlanPaging re-derives a plan page's cursor after the budget has cut the list,
// the same contract ReconcileOccurrencePaging keeps for the occurrence list. A rename's
// `edits` and a delete's `blocking_refs` are the same paged shape over a different
// member, so the reconciler is the occurrence one; this function names the plan's
// members so a caller picks the right list from the operation alone.
func ReconcilePlanPaging(workspaceID, symbol, op string, out []byte) []byte {
	switch op {
	case "rename":
		return reconcilePagedList(workspaceID, symbol, op, "edits", out)
	case "delete":
		return reconcilePagedList(workspaceID, symbol, op, "blocking_refs", out)
	}
	return out
}
