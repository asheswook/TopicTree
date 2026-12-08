package tree

import (
	"slices"

	"knowledgetree/internal/jsstr"
)

type ApplyContext struct {
	UserMessageID string            `json:"user_message_id"`
	Sequence      int               `json:"sequence"`
	Texts         map[string]string `json:"texts,omitempty"`
}
type LogImage struct {
	Nodes []Node   `json:"nodes"`
	Links []Link   `json:"links"`
	Noise []string `json:"noise"`
}
type LogEntry struct {
	Op            string   `json:"op"`
	UserMessageID string   `json:"user_message_id"`
	Before        LogImage `json:"before"`
	After         LogImage `json:"after"`
}
type Applied struct {
	State   TreeState  `json:"state"`
	Touched []string   `json:"touched"`
	Log     []LogEntry `json:"log"`
}

func LinkKeyOf(l Link) string {
	if l.Kind == LinkReference {
		a, b := l.From, l.To
		if a > b {
			a, b = b, a
		}
		return image([]string{"ref", a, b})
	}
	return image([]string{l.From, l.To, l.Kind})
}
func unionOrdered(s TreeState, lists ...[]string) []string {
	all := map[string]bool{}
	for _, ids := range lists {
		for _, id := range ids {
			all[id] = true
		}
	}
	return filter(s.Processed, func(id string) bool { return all[id] })
}

// A JS Map retains the first insertion position and the last value for each key.
func dedupeLast[T any](values []T, key func(T) string) []T {
	indices := map[string]int{}
	out := make([]T, 0, len(values))
	for _, v := range values {
		k := key(v)
		if i, ok := indices[k]; ok {
			out[i] = v
		} else {
			indices[k] = len(out)
			out = append(out, v)
		}
	}
	return out
}
func live1(s TreeState, id, code string) (*Node, error) {
	n := ByID(s, id)
	if n == nil || n.Status == NodeMerged {
		return nil, &TreeError{code, id}
	}
	return n, nil
}
func front[T any](xs []T, n int) []T { return xs[:min(len(xs), n)] }
func tail[T any](xs []T, n int) []T  { return xs[max(0, len(xs)-n):] }
func aliasesFor(title string, as []string) []string {
	return front(filter(Unique(as), func(a string) bool { return a != title }), maxAliases)
}
func createNode(s *TreeState, op Op, seq int) (*Node, error) {
	if ByID(*s, op.ID) != nil {
		return nil, &TreeError{"node_id_collision", op.ID}
	}
	depth := 0
	if nonempty(op.ParentID) {
		p, err := live1(*s, *op.ParentID, "invalid_parent")
		if err != nil {
			return nil, err
		}
		depth = p.Depth + 1
	}
	title := jsstr.TrimSpace(op.Title)
	if title == "" {
		return nil, &TreeError{Code: "empty_title"}
	}
	s.Nodes = append(s.Nodes, Node{
		ID: op.ID, ParentID: clonePtr(op.ParentID), Kind: op.Kind, Title: title, Aliases: aliasesFor(title, op.Aliases),
		Summary: []Fact{}, Entities: front(Unique(op.Entities), maxEntities), Owners: []string{}, Mentions: []string{},
		Status: NodeActive, Depth: depth, CreatedSequence: seq, UpdatedSequence: seq,
	})
	return &s.Nodes[len(s.Nodes)-1], nil
}
func bump(n *Node, seq int) { n.Revision++; n.UpdatedSequence = seq }
func attach(s *TreeState, op Op, ctx ApplyContext) error {
	id := op.UserMessageID
	if id != ctx.UserMessageID {
		return &TreeError{"attach_foreign_exchange", id}
	}
	n, err := live1(*s, op.NodeID, "attach_to_nonlive")
	if err != nil {
		return err
	}
	if slices.Contains(s.Processed, id) || OwnerNodeOf(*s, id) != nil {
		return &TreeError{"owner_not_exactly_one", id}
	}
	n.Owners = append(n.Owners, id)
	bump(n, ctx.Sequence)
	s.Processed = append(s.Processed, id)
	s.Sequence[id] = ctx.Sequence
	if op.Noise {
		s.Noise = append(s.Noise, id)
		return nil
	}
	ents := front(Unique(op.Entities), 8)
	s.Entities[id] = ents
	n.Entities = tail(Unique(append(n.Entities, ents...)), maxEntities)
	for _, mid := range Unique(op.Mentions) {
		if m := ByID(*s, mid); m != nil && m.Status != NodeMerged && m.ID != n.ID {
			m.Mentions = Unique(append(m.Mentions, id))
			bump(m, ctx.Sequence)
		}
	}
	return nil
}
func patchSummary(n *Node, op Op, seq int) error {
	if len(Unique(op.Remove)) != len(op.Remove) {
		return &TreeError{Code: "invalid_fact_index"}
	}
	for _, i := range op.Remove {
		if i >= len(n.Summary) {
			return &TreeError{Code: "invalid_fact_index"}
		}
	}
	next := make([]Fact, 0, len(n.Summary)+len(op.Facts))
	for i, f := range n.Summary {
		if !slices.Contains(op.Remove, i) {
			next = append(next, f)
		}
	}
	next = append(next, op.Facts...)
	if len(next) > SummaryMaxFacts {
		return &TreeError{"summary_over_24_facts", n.ID}
	}
	n.Summary = next
	if len(op.Aliases) > 0 {
		n.Aliases = aliasesFor(n.Title, append(n.Aliases, op.Aliases...))
	}
	bump(n, seq)
	return nil
}
func mergeNodes(s *TreeState, op Op, seq int) error {
	if op.From == op.Into {
		return &TreeError{Code: "self_merge"}
	}
	from, into := ByID(*s, op.From), ByID(*s, op.Into)
	if from == nil || into == nil || from.Status == NodeMerged || into.Status == NodeMerged {
		return &TreeError{Code: "merge_not_live"}
	}
	if Related(*s, op.From, op.Into) {
		return &TreeError{Code: "merge_ancestor_relation"}
	}
	facts := op.Summary
	if facts == nil {
		facts = tail(dedupeLast(append(into.Summary, from.Summary...), func(f Fact) string { return image(f) }), SummaryMaxFacts)
	}
	into.Owners = unionOrdered(*s, into.Owners, from.Owners)
	into.Mentions = filter(Unique(append(into.Mentions, from.Mentions...)), func(id string) bool { return !slices.Contains(into.Owners, id) })
	into.Aliases = aliasesFor(into.Title, append(append(into.Aliases, from.Title), from.Aliases...))
	into.Entities = tail(Unique(append(into.Entities, from.Entities...)), maxEntities)
	into.Summary = facts
	bump(into, seq)
	for i := range s.Nodes {
		c := &s.Nodes[i]
		if pointsTo(c.ParentID, from.ID) && c.Status != NodeMerged {
			c.ParentID = clonePtr(&into.ID)
			c.Revision++
		}
	}
	from.Status, from.MergedInto, from.ParentID = NodeMerged, clonePtr(&into.ID), nil
	from.Owners, from.Mentions = []string{}, []string{}
	bump(from, seq)
	for i := range s.Links {
		l := &s.Links[i]
		if l.From == from.ID {
			l.From = into.ID
		}
		if l.To == from.ID {
			l.To = into.ID
		}
	}
	s.Links = dedupeLast(filter(s.Links, func(l Link) bool { return l.From != l.To }), LinkKeyOf)
	return RecomputeDepth(s)
}
func splitNode(s *TreeState, op Op, seq int) error {
	n, err := live1(*s, op.NodeID, "split_not_live")
	if err != nil {
		return err
	}
	if len(n.Owners) < SplitMinOwners {
		return &TreeError{"split_below_threshold", n.ID}
	}
	all := []string{}
	for _, p := range op.Parts {
		all = append(all, p.Owners...)
	}
	if len(all) != len(n.Owners) || len(Unique(all)) != len(all) {
		return &TreeError{"invalid_split_partition", n.ID}
	}
	for _, id := range all {
		if !slices.Contains(n.Owners, id) {
			return &TreeError{"invalid_split_partition", n.ID}
		}
	}
	for _, p := range op.Parts {
		var es []string
		for _, id := range p.Owners {
			es = append(es, s.Entities[id]...)
		}
		c, err := createNode(s, Op{ID: p.ID, Kind: p.Kind, Title: p.Title, Aliases: p.Aliases, Entities: front(Unique(es), 30), ParentID: &op.NodeID}, seq)
		if err != nil {
			return err
		}
		c.Owners, c.Summary, c.Revision = unionOrdered(*s, p.Owners), p.Facts, 1
	}
	n = ByID(*s, op.NodeID)
	n.Owners = []string{}
	bump(n, seq)
	return RecomputeDepth(s)
}
func sameParent(a, b *string) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}
func createParent(s *TreeState, op Op, seq int) error {
	if len(Unique(op.MemberIDs)) < 2 {
		return &TreeError{Code: "invalid_parent_members"}
	}
	ms := make([]*Node, 0, len(op.MemberIDs))
	for _, id := range op.MemberIDs {
		m, err := live1(*s, id, "invalid_parent_members")
		if err != nil {
			return &TreeError{Code: "invalid_parent_members"}
		}
		ms = append(ms, m)
	}
	shared := ms[0].ParentID
	var es []string
	for _, m := range ms {
		if !sameParent(m.ParentID, shared) {
			return &TreeError{Code: "parent_members_differ"}
		}
		es = append(es, m.Entities...)
	}
	p, err := createNode(s, Op{ID: op.ID, Kind: op.Kind, Title: op.Title, Aliases: op.Aliases, Entities: front(Unique(es), 30), ParentID: shared}, seq)
	if err != nil {
		return err
	}
	p.Summary, p.Revision = op.Facts, 1
	for _, id := range op.MemberIDs {
		m := ByID(*s, id)
		m.ParentID = clonePtr(&p.ID)
		m.Revision++
	}
	return RecomputeDepth(s)
}
func addLink(s *TreeState, op Op) error {
	a, b := ByID(*s, op.From), ByID(*s, op.To)
	if a == nil || b == nil || a.Status == NodeMerged || b.Status == NodeMerged || a.ID == b.ID {
		return &TreeError{Code: "invalid_link"}
	}
	if op.Kind == LinkGoverns && a.Kind != NodeRule {
		return &TreeError{Code: "governs_needs_rule_source"}
	}
	l := Link{From: op.From, To: op.To, Kind: op.Kind, Evidence: op.Evidence, Confidence: op.Confidence, Revision: 1}
	k := LinkKeyOf(l)
	for _, old := range s.Links {
		if LinkKeyOf(old) == k {
			l.Revision = old.Revision + 1
			break
		}
	}
	s.Links = append(filter(s.Links, func(old Link) bool { return LinkKeyOf(old) != k }), l)
	return nil
}
func hasChildren(s TreeState, id string) bool {
	for _, n := range s.Nodes {
		if n.Status != NodeMerged && pointsTo(n.ParentID, id) {
			return true
		}
	}
	return false
}
func deadChain(s TreeState, id string) ([]string, map[string]bool) {
	dead, order := map[string]bool{id: true}, []string{id}
	for grew := true; grew; {
		grew = false
		for _, n := range s.Nodes {
			if n.Status == NodeMerged && nonempty(n.MergedInto) && dead[*n.MergedInto] && !dead[n.ID] {
				dead[n.ID] = true
				order = append(order, n.ID)
				grew = true
			}
		}
	}
	return order, dead
}
func removeNodes(s *TreeState, dead map[string]bool) {
	s.Nodes = filter(s.Nodes, func(n Node) bool { return !dead[n.ID] })
	s.Links = filter(s.Links, func(l Link) bool { return !dead[l.From] && !dead[l.To] })
}
func applyOp(s *TreeState, op Op, ctx ApplyContext) error {
	seq := ctx.Sequence
	switch op.Op {
	case "create_node":
		_, err := createNode(s, op, seq)
		return err
	case "attach":
		return attach(s, op, ctx)
	case "merge":
		return mergeNodes(s, op, seq)
	case "split":
		return splitNode(s, op, seq)
	case "create_parent":
		return createParent(s, op, seq)
	case "add_link":
		return addLink(s, op)
	}
	n, err := live1(*s, op.NodeID, "not_live")
	if err != nil {
		return err
	}
	switch op.Op {
	case "patch_summary":
		return patchSummary(n, op, seq)
	case "set_summary":
		n.Summary = op.Facts
		bump(n, seq)
	case "set_status":
		n.Status = op.Status
		bump(n, seq)
	case "set_kind":
		if op.Kind == NodeRule && hasChildren(*s, n.ID) {
			return &TreeError{"rule_with_children", n.ID}
		}
		n.Kind = op.Kind
		bump(n, seq)
		if op.Kind != NodeRule {
			s.Links = filter(s.Links, func(l Link) bool { return l.Kind != LinkGoverns || l.From != n.ID })
		}
	case "set_parent":
		if op.ParentID != nil {
			p, err := live1(*s, *op.ParentID, "invalid_parent")
			if err != nil {
				return err
			}
			if p.ID == n.ID {
				return &TreeError{"parent_cycle", n.ID}
			}
			for _, a := range Ancestors(*s, p.ID) {
				if a.ID == n.ID {
					return &TreeError{"parent_cycle", n.ID}
				}
			}
		}
		n.ParentID = clonePtr(op.ParentID)
		bump(n, seq)
		return RecomputeDepth(s)
	case "set_title":
		title := jsstr.TrimSpace(op.Title)
		if title == "" {
			return &TreeError{Code: "empty_title"}
		}
		n.Title, n.Aliases = title, aliasesFor(title, op.Aliases)
		bump(n, seq)
	case "drop_node":
		if len(n.Owners) > 0 || hasChildren(*s, n.ID) {
			return &TreeError{"drop_nonempty_node", n.ID}
		}
		_, dead := deadChain(*s, n.ID)
		removeNodes(s, dead)
	}
	return nil
}
func OpEvidence(ops []Op) []Evidence {
	out := []Evidence{}
	add := func(fs []Fact) {
		for _, f := range fs {
			out = append(out, f.Evidence...)
		}
	}
	for _, op := range ops {
		switch op.Op {
		case "patch_summary", "set_summary", "create_parent":
			add(op.Facts)
		case "merge":
			add(op.Summary)
		case "split":
			for _, p := range op.Parts {
				add(p.Facts)
			}
		case "add_link":
			out = append(out, op.Evidence...)
		}
	}
	return out
}
func image(v any) string {
	b, err := jsstr.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}
func nodeImage(s TreeState) map[string]string {
	out := make(map[string]string, len(s.Nodes))
	for _, n := range s.Nodes {
		out[n.ID] = image(n)
	}
	return out
}
func linkImage(s TreeState) map[string]string {
	out := make(map[string]string, len(s.Links))
	for _, l := range s.Links {
		out[LinkKeyOf(l)] = image(l)
	}
	return out
}
func entry(op, user string, pre, post TreeState) LogEntry {
	a, b, c, d := nodeImage(pre), nodeImage(post), linkImage(pre), linkImage(post)
	side := func(s TreeState) LogImage {
		ns := filter(s.Nodes, func(n Node) bool { return a[n.ID] != b[n.ID] })
		for i := range ns {
			ns[i] = cloneNode(ns[i])
		}
		ls := filter(s.Links, func(l Link) bool { k := LinkKeyOf(l); return c[k] != d[k] })
		for i := range ls {
			ls[i] = cloneLink(ls[i])
		}
		return LogImage{ns, ls, filter(s.Noise, func(x string) bool { return !slices.Contains(pre.Noise, x) || !slices.Contains(post.Noise, x) })}
	}
	return LogEntry{op, user, side(pre), side(post)}
}

// ApplyOps validates the whole batch before running any operation on its private copy.
func ApplyOps(state TreeState, ops []Op, ctx ApplyContext) (Applied, error) {
	s, parsed, log := Clone(state), make([]Op, 0, len(ops)), make([]LogEntry, 0, len(ops))
	for _, op := range ops {
		b, err := op.MarshalJSON()
		if err != nil {
			return Applied{}, err
		}
		p, err := DecodeOp(b)
		if err != nil {
			return Applied{}, err
		}
		parsed = append(parsed, p)
	}
	for _, op := range parsed {
		pre := Clone(s)
		if err := applyOp(&s, op, ctx); err != nil {
			return Applied{}, err
		}
		log = append(log, entry(op.Op, ctx.UserMessageID, pre, s))
	}
	if err := ValidateState(s); err != nil {
		return Applied{}, err
	}
	es := OpEvidence(parsed)
	for _, e := range es {
		if seq, ok := s.Sequence[e.UserMessageID]; !ok || seq > ctx.Sequence {
			return Applied{}, &TreeError{"invalid_or_future_evidence", e.UserMessageID}
		}
	}
	if ctx.Texts != nil {
		for _, e := range es {
			if text, ok := ctx.Texts[e.MessageID]; !ok || !jsstr.Includes(text, e.Quote) {
				return Applied{}, &TreeError{"quote_not_in_source", e.MessageID}
			}
		}
	}
	before, after := nodeImage(state), nodeImage(s)
	touched := []string{}
	for _, n := range s.Nodes {
		if before[n.ID] != after[n.ID] {
			touched = append(touched, n.ID)
		}
	}
	return Applied{s, touched, log}, nil
}
