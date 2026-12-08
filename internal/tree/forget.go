package tree

type Forgotten struct {
	State   TreeState `json:"state"`
	Touched []string  `json:"touched"`
	Removed []string  `json:"removed"`
}

func ForgetExchanges(state TreeState, ids []string) (Forgotten, error) {
	s, gone := Clone(state), map[string]bool{}
	for _, id := range ids {
		gone[id] = true
	}
	keep := func(id string) bool { return !gone[id] }
	keepEvidence := func(e Evidence) bool { return keep(e.UserMessageID) }
	touched, touchOrder, removed := map[string]bool{}, []string{}, []string{}
	touch := func(id string) {
		if !touched[id] {
			touched[id] = true
			touchOrder = append(touchOrder, id)
		}
	}
	for i := range s.Nodes {
		n := &s.Nodes[i]
		owners, mentions := filter(n.Owners, keep), filter(n.Mentions, keep)
		summary := make([]Fact, 0, len(n.Summary))
		changed := len(owners) != len(n.Owners) || len(mentions) != len(n.Mentions)
		for _, f := range n.Summary {
			es := filter(f.Evidence, keepEvidence)
			if len(es) != len(f.Evidence) || len(es) == 0 {
				changed = true
			}
			if len(es) > 0 {
				f.Evidence = es
				summary = append(summary, f)
			}
		}
		if changed {
			n.Owners, n.Mentions, n.Summary = owners, mentions, summary
			n.Revision++
			touch(n.ID)
		}
	}
	links := make([]Link, 0, len(s.Links))
	for _, l := range s.Links {
		l.Evidence = filter(l.Evidence, keepEvidence)
		if len(l.Evidence) > 0 {
			links = append(links, l)
		}
	}
	s.Links = links
	s.Processed, s.Noise = filter(s.Processed, keep), filter(s.Noise, keep)
	for id := range gone {
		delete(s.Sequence, id)
		delete(s.Entities, id)
	}
	for changed := true; changed; {
		changed = false
		for _, n := range Live(s) {
			if len(n.Owners) > 0 || len(n.Mentions) > 0 || len(n.Summary) > 0 || hasChildren(s, n.ID) {
				continue
			}
			order, dead := deadChain(s, n.ID)
			removeNodes(&s, dead)
			removed = append(append(removed, order[1:]...), n.ID)
			delete(touched, n.ID)
			if nonempty(n.ParentID) && ByID(s, *n.ParentID) != nil {
				touch(*n.ParentID)
			}
			changed = true
		}
	}
	if err := RecomputeDepth(&s); err != nil {
		return Forgotten{}, err
	}
	if err := ValidateState(s); err != nil {
		return Forgotten{}, err
	}
	return Forgotten{s, filter(Unique(touchOrder), func(id string) bool { return touched[id] && ByID(s, id) != nil }), removed}, nil
}
