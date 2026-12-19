// SPDX-License-Identifier: MIT
// Copyright 2026 xMustard contributors

package workspaceops

// Fusing the lanes of `search mode=task` (C-FRAMES.2). Each lane answers its ranges in
// its own order; the page is their reciprocal rank fusion (RRF, K = 60): a range scores
// the sum, over the lanes that produced it, of 1/(K + its rank in that lane), so a range
// two lanes agree on rises above one only a single lane found, and no lane's raw score,
// which has no common scale with another's, enters. The fusion is deterministic: the
// lanes are read in a fixed order, a tie in score goes to the range whose best lane comes
// first in that order (frame, identifier, path, concept, editloc, neighbour), then to its
// position in that lane, and no clock or hash order enters.
//
// A lane's rank is a range's 1-based position in it, with two exceptions:
//
//   - the identifier and path lanes answer what the task names, one range per name in
//     the task's word order, which is not a relevance order, so every range in them ranks
//     1, and a named range a ranked lane also found rises above the other named ones;
//   - the neighbour lane's ranks are offset by taskNeighbourRankOffset (3), so a caller
//     or callee of a named symbol never outranks the ranked lanes' own leaders.
//
// Two floors come before the fusion's score, so the page keeps what main's lane order
// guaranteed (C-FRAMES.1, WS-52):
//
//  1. each trace's innermost repository frame (the frame lane's leaders) keeps the top
//     of the page, in the frame lane's order. A traceback names where the code failed,
//     which no ranking of the task's words does, and a range the concept and
//     edit-location lanes agree on (an outer frame whose name the trace repeats, most
//     often) would otherwise outrank it;
//  2. then every range the identifier or path lane produced, ordered among themselves by
//     the fusion's score. The task names them, so a task naming three functions yields
//     those three ranges on a page of three, even when the concept and edit-location
//     lanes agree on a common word's hit: two ranked lanes agreeing score at least
//     2/70, above any single lane's 1/61.
//
// Everything else (the deeper frames, the concept, edit-location and neighbour lanes'
// ranges) follows, ordered by the fusion's score.
//
// The same range from two lanes is one range: it keeps the first lane's kind, path,
// lines, name and why, lists every lane that produced it, and its why names the other
// lanes, so the evidence of each survives the merge.

import (
	"slices"
	"strings"
)

// taskRRFK is the fusion's K: a lane's first range adds 1/61, its tenth 1/70.
const taskRRFK = 60

// taskNeighbourRankOffset is the neighbour lane's rank offset.
const taskNeighbourRankOffset = 3

// The lanes, in the fixed order that breaks a tie.
const (
	laneFrame      = "frame"
	laneIdentifier = "identifier"
	lanePath       = "path"
	laneConcept    = "concept"
	laneEditLoc    = "editloc"
	laneNeighbour  = "neighbour"
)

// taskLaneOrder is the tie order.
var taskLaneOrder = []string{laneFrame, laneIdentifier, lanePath, laneConcept, laneEditLoc, laneNeighbour}

// TaskLaneOrder is the fusion's lane order, which breaks a tie (the docs resource states
// it).
func TaskLaneOrder() []string { return slices.Clone(taskLaneOrder) }

// taskLaneRanks are the rules a lane's ranks follow (see the package comment above).
var taskLaneRanks = map[string]struct {
	named  bool
	offset int
}{
	laneIdentifier: {named: true},
	lanePath:       {named: true},
	laneNeighbour:  {offset: taskNeighbourRankOffset},
}

// taskFusedRange is one range as the fusion accumulates it.
type taskFusedRange struct {
	r     TaskRange
	score float64
	lane  int // the index in taskLaneOrder of the first lane that produced it
	pos   int // its position in that lane
}

// fuseTaskLanes fuses the lanes' ranges (keyed by lane name) into one ordered list.
func fuseTaskLanes(lanes map[string][]TaskRange) []TaskRange {
	var fused []*taskFusedRange
	for li, lane := range taskLaneOrder {
		rule := taskLaneRanks[lane]
		var seen []*taskFusedRange
		for pos, r := range lanes[lane] {
			rank := pos + 1
			if rule.named {
				rank = 1
			}
			rank += rule.offset
			contribution := 1 / float64(taskRRFK+rank)
			var into *taskFusedRange
			for _, f := range fused {
				if taskSameRange(&f.r, &r) {
					into = f
					break
				}
			}
			switch {
			case into == nil:
				r.Lanes = []string{lane}
				fused = append(fused, &taskFusedRange{r: r, score: contribution, lane: li, pos: pos})
				seen = append(seen, fused[len(fused)-1])
			case slices.Contains(seen, into):
				// a lane that answers one range twice counts it once, at its best rank
			default:
				seen = append(seen, into)
				into.score += contribution
				into.r.Lanes = append(into.r.Lanes, lane)
				into.r.Why += "; also " + taskLaneNote(lane, &r)
				if into.r.uid == "" {
					into.r.uid = r.uid
				}
			}
		}
	}
	slices.SortStableFunc(fused, func(a, b *taskFusedRange) int {
		ta, tb := taskFusionTier(&a.r), taskFusionTier(&b.r)
		switch {
		case ta != tb:
			return ta - tb
		case ta == 0:
			// pinned frames come from the frame lane, so its order is their position
			return a.pos - b.pos
		case a.score > b.score:
			return -1
		case a.score < b.score:
			return 1
		case a.lane != b.lane:
			return a.lane - b.lane
		}
		return a.pos - b.pos
	})
	out := make([]TaskRange, len(fused))
	for i, f := range fused {
		out[i] = f.r
	}
	return out
}

// taskFusionTier is the floor a fused range sorts in: 0 for a trace's innermost
// repository frame, 1 for a range the identifier or path lane produced, 2 for the rest.
func taskFusionTier(r *TaskRange) int {
	switch {
	case r.pinned:
		return 0
	case slices.Contains(r.Lanes, laneIdentifier) || slices.Contains(r.Lanes, lanePath):
		return 1
	}
	return 2
}

// taskLaneNote is how a merged range's why names a further lane that produced it: the
// lane, and for the edit-location lane the stage's score.
func taskLaneNote(lane string, r *TaskRange) string {
	if r.note != "" {
		return r.note
	}
	return "lane=" + lane
}

// taskSameRange reports whether two lanes' ranges are one range: the same kind and path
// and, for symbols, the same declaration (equal UIDs when both carry one; else the same
// final name segment, `Allow` in `TokenBucket/Allow`, with the same first line or one
// range's lines holding the other's first line, which is how a neighbour placed on its
// reference line meets the declaration); for files, the same first line.
//
// Span containment never joins a container to a member that shares its name: when one
// name path nests the other (`Store` and `Store/Store`, a Java class and its
// constructor), the class's lines hold the constructor's, so the two need the same first
// line to be one range. The frame lane carries no UID (the outline it reads has none),
// so this is what keeps a class the task names apart from the constructor a frame
// resolved into.
func taskSameRange(a, b *TaskRange) bool {
	if a.Kind != b.Kind || a.Path != b.Path {
		return false
	}
	if a.uid != "" && b.uid != "" {
		return a.uid == b.uid
	}
	af, bf := taskFirstLine(a), taskFirstLine(b)
	if a.Kind != "symbol" {
		return af == bf
	}
	if tail := taskNameTail(a.Name); tail != taskNameTail(b.Name) {
		return false
	}
	if taskNameNests(a.Name, b.Name) || taskNameNests(b.Name, a.Name) {
		return af == bf
	}
	return af == bf || taskSpanHolds(a, bf) || taskSpanHolds(b, af)
}

// taskNameNests reports whether name path outer is a strict ancestor of inner
// (`Store` of `Store/Store`, `a.B` of `a.B.c`).
func taskNameNests(outer, inner string) bool {
	return outer != "" && len(inner) > len(outer) && strings.HasPrefix(inner, outer) &&
		strings.ContainsRune("/.", rune(inner[len(outer)]))
}

func taskFirstLine(r *TaskRange) int {
	if len(r.Lines) == 0 {
		return 0
	}
	return r.Lines[0]
}

// taskSpanHolds reports whether r's lines hold line.
func taskSpanHolds(r *TaskRange, line int) bool {
	return len(r.Lines) > 0 && line > 0 && r.Lines[0] <= line && line <= r.Lines[len(r.Lines)-1]
}

// taskNameTail is a name path's last segment (`TokenBucket/Allow` and `Allow` share it).
func taskNameTail(name string) string {
	if i := strings.LastIndexAny(name, "/."); i >= 0 {
		return name[i+1:]
	}
	return name
}
