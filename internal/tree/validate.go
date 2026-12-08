package tree

import "slices"

func ValidateState(s TreeState, currentSequence ...int) error {
	ids := nodeIndex(s)
	if len(ids) != len(s.Nodes) {
		return &TreeError{Code: "duplicate_node"}
	}
	processed := make(map[string]bool, len(s.Processed))
	for _, id := range s.Processed {
		if processed[id] {
			return &TreeError{Code: "duplicate_processed"}
		}
		processed[id] = true
	}
	evidence := func(es []Evidence) error {
		for _, e := range es {
			id := e.UserMessageID
			seq, ok := s.Sequence[id]
			if !processed[id] || !ok || (len(currentSequence) > 0 && seq > currentSequence[0]) {
				return &TreeError{"invalid_or_future_evidence", id}
			}
		}
		return nil
	}
	ownership := make(map[string]int, len(s.Processed))
	for _, n := range s.Nodes {
		if n.Status == NodeMerged {
			visited, target := map[string]bool{n.ID: true}, n.MergedInto
			if len(n.Owners) > 0 || len(n.Mentions) > 0 || !nonempty(target) {
				return &TreeError{"invalid_merge", n.ID}
			}
			for {
				if !nonempty(target) || visited[*target] {
					return &TreeError{"invalid_merge_chain", n.ID}
				}
				visited[*target] = true
				dest := ids[*target]
				if dest == nil {
					return &TreeError{"invalid_merge_target", n.ID}
				}
				if dest.Status != NodeMerged {
					break
				}
				target = dest.MergedInto
			}
		} else {
			if n.MergedInto != nil {
				return &TreeError{"invalid_merge", n.ID}
			}
			if n.ParentID != nil {
				if p := ids[*n.ParentID]; p == nil || p.Status == NodeMerged {
					return &TreeError{"invalid_parent", n.ID}
				}
			}
		}
		for _, list := range [][]string{n.Owners, n.Mentions} {
			for _, id := range list {
				if !processed[id] {
					return &TreeError{"future_member", id}
				}
			}
		}
		for _, id := range n.Owners {
			ownership[id]++
		}
		for _, id := range n.Owners {
			if slices.Contains(n.Mentions, id) {
				return &TreeError{"owner_also_mention", n.ID}
			}
		}
		if len(n.Summary) > SummaryMaxFacts {
			return &TreeError{"summary_over_24_facts", n.ID}
		}
		for _, f := range n.Summary {
			if err := evidence(f.Evidence); err != nil {
				return err
			}
		}
	}
	for _, n := range s.Nodes {
		d, seen := 0, map[string]bool{n.ID: true}
		for cur := n.ParentID; nonempty(cur); {
			if seen[*cur] {
				return &TreeError{"parent_cycle", n.ID}
			}
			seen[*cur] = true
			d++
			if p := ids[*cur]; p != nil {
				cur = p.ParentID
			} else {
				cur = nil
			}
		}
		if n.Depth != d {
			return &TreeError{"depth_mismatch", n.ID}
		}
	}
	for _, id := range s.Processed {
		if ownership[id] != 1 {
			return &TreeError{Code: "owner_not_exactly_one"}
		}
	}
	for _, id := range s.Noise {
		if !processed[id] {
			return &TreeError{Code: "noise_not_processed"}
		}
	}
	for _, l := range s.Links {
		a, b := ids[l.From], ids[l.To]
		if a == nil || b == nil || l.From == l.To || a.Status == NodeMerged || b.Status == NodeMerged {
			return &TreeError{Code: "invalid_link"}
		}
		if err := evidence(l.Evidence); err != nil {
			return err
		}
	}
	return nil
}
