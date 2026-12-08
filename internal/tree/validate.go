package tree

import "slices"

// ValidateState checks the whole-state invariants. When currentSequence is
// non-nil, every cited exchange must also have a sequence not above it.
func ValidateState(s Snapshot, currentSequence ...int) error {
	ids := nodeIndex(s)
	if len(ids) != len(s.Nodes) {
		return &Error{Code: "duplicate_node"}
	}
	processed := make(map[string]bool, len(s.Processed))
	for _, id := range s.Processed {
		processed[id] = true
	}
	if len(processed) != len(s.Processed) {
		return &Error{Code: "duplicate_processed"}
	}
	evidence := func(es []Evidence) error {
		for _, e := range es {
			id := e.UserMessageID
			seq, ok := s.Sequence[id]
			if !processed[id] || !ok || (len(currentSequence) > 0 && seq > currentSequence[0]) {
				return &Error{"invalid_or_future_evidence", id}
			}
		}
		return nil
	}
	ownership := make(map[string]int, len(s.Processed))
	var owned []string // ownership keys in insertion order
	for _, n := range s.Nodes {
		if n.Status == NodeMerged {
			visited, target := map[string]bool{n.ID: true}, n.MergedInto
			if len(n.Owners) > 0 || len(n.Mentions) > 0 || !nonempty(target) {
				return &Error{"invalid_merge", n.ID}
			}
			for {
				if !nonempty(target) || visited[*target] {
					return &Error{"invalid_merge_chain", n.ID}
				}
				visited[*target] = true
				dest := ids[*target]
				if dest == nil {
					return &Error{"invalid_merge_target", n.ID}
				}
				if dest.Status != NodeMerged {
					break
				}
				target = dest.MergedInto
			}
		} else {
			if n.MergedInto != nil {
				return &Error{"invalid_merge", n.ID}
			}
			if n.ParentID != nil {
				if p := ids[*n.ParentID]; p == nil || p.Status == NodeMerged {
					return &Error{"invalid_parent", n.ID}
				}
			}
		}
		for _, id := range slices.Concat(n.Owners, n.Mentions) {
			if !processed[id] {
				return &Error{"future_member", id}
			}
		}
		for _, id := range n.Owners {
			if ownership[id] == 0 {
				owned = append(owned, id)
			}
			ownership[id]++
		}
		if slices.ContainsFunc(n.Owners, func(o string) bool { return slices.Contains(n.Mentions, o) }) {
			return &Error{"owner_also_mention", n.ID}
		}
		if len(n.Summary) > SummaryMaxFacts {
			return &Error{"summary_over_24_facts", n.ID}
		}
		for _, f := range n.Summary {
			if err := evidence(f.Evidence); err != nil {
				return err
			}
		}
	}
	for _, n := range s.Nodes {
		d, seen := 0, map[string]bool{n.ID: true}
		for cur := n.ParentID; nonempty(cur); d++ {
			if seen[*cur] {
				return &Error{"parent_cycle", n.ID}
			}
			seen[*cur] = true
			if p := ids[*cur]; p != nil {
				cur = p.ParentID
			} else {
				cur = nil
			}
		}
		if n.Depth != d {
			return &Error{"depth_mismatch", n.ID}
		}
	}
	if slices.ContainsFunc(s.Processed, func(id string) bool { return ownership[id] != 1 }) ||
		slices.ContainsFunc(owned, func(id string) bool { return !processed[id] }) {
		return &Error{Code: "owner_not_exactly_one"}
	}
	if slices.ContainsFunc(s.Noise, func(id string) bool { return !processed[id] }) {
		return &Error{Code: "noise_not_processed"}
	}
	for _, l := range s.Links {
		a, b := ids[l.From], ids[l.To]
		if a == nil || b == nil || l.From == l.To || a.Status == NodeMerged || b.Status == NodeMerged {
			return &Error{Code: "invalid_link"}
		}
		if err := evidence(l.Evidence); err != nil {
			return err
		}
	}
	return nil
}
