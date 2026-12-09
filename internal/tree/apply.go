package tree

import (
	"fmt"
	"slices"

	"github.com/asheswook/topictree/internal/jsstr"
)

// ApplyContext describes the exchange a batch is applied for.
type ApplyContext struct {
	// UserMessageID is the exchange being processed; attach may only own it.
	UserMessageID string `json:"user_message_id"`
	// Sequence is the message sequence of that exchange.
	Sequence int `json:"sequence"`
	// Texts maps message id to exact text for every message cited by new
	// evidence. When non-nil (even if empty), each quote must occur in its text.
	Texts map[string]string `json:"texts,omitempty"`
}

// LogImage is one side of a LogEntry: the nodes and links an operation
// changed, and the noise ids it added or removed.
type LogImage struct {
	Nodes []Node   `json:"nodes"`
	Links []Link   `json:"links"`
	Noise []string `json:"noise"`
}

// LogEntry records the before and after images of one operation.
type LogEntry struct {
	Op            string   `json:"op"`
	UserMessageID string   `json:"user_message_id"`
	Before        LogImage `json:"before"`
	After         LogImage `json:"after"`
}

// Applied is the result of ApplyOps.
type Applied struct {
	State Snapshot `json:"state"`
	// Touched lists, in state order, every node whose JSON image changed.
	Touched []string   `json:"touched"`
	Log     []LogEntry `json:"log"`
}

// LinkKeyOf identifies a link for deduplication: reference links are
// undirected, other kinds are keyed by direction and kind.
func LinkKeyOf(l Link) string {
	if l.Kind == LinkReference {
		a, b := l.From, l.To
		if jsstr.CompareUTF16(a, b) > 0 {
			a, b = b, a
		}
		return image([]string{"ref", a, b})
	}
	return image([]string{l.From, l.To, string(l.Kind)})
}

// unionOrdered returns the processed exchanges found in any list, in processed
// order. upstream: ids that are not processed are dropped.
func unionOrdered(s *Snapshot, lists ...[]string) []string {
	all := map[string]bool{}
	for _, ids := range lists {
		for _, id := range ids {
			all[id] = true
		}
	}
	return filter(s.Processed, func(id string) bool { return all[id] })
}

// dedupeLast keeps one value per key at the key's first position with the
// key's last value, as building a JS Map does.
func dedupeLast[T any](values []T, key func(T) string) []T {
	indices := map[string]int{}
	out := make([]T, 0, len(values))
	for _, v := range values {
		k := key(v)
		if i, ok := indices[k]; ok {
			out[i] = v
			continue
		}
		indices[k] = len(out)
		out = append(out, v)
	}
	return out
}

func live1(s *Snapshot, id, code string) (*Node, error) {
	n := ByID(*s, id)
	if n == nil || n.Status == NodeMerged {
		return nil, &Error{code, id}
	}
	return n, nil
}

func aliasesFor(title string, as []string) []string {
	return sliceEnd(filter(Unique(as), func(a string) bool { return a != title }), maxAliases)
}

func bump(n *Node, seq int) {
	n.Revision++
	n.UpdatedSequence = seq
}

// createNode appends the node and returns its index (pointers into s.Nodes
// do not survive a later append).
func createNode(s *Snapshot, op Op, seq int) (int, error) {
	if ByID(*s, op.ID) != nil {
		return 0, &Error{"node_id_collision", op.ID}
	}
	depth := 0
	if nonempty(op.ParentID) {
		p := ByID(*s, *op.ParentID)
		if p == nil || p.Status == NodeMerged {
			return 0, &Error{"invalid_parent", *op.ParentID}
		}
		depth = p.Depth + 1
	}
	title := jsstr.TrimSpace(op.Title)
	if title == "" {
		return 0, &Error{Code: "empty_title"}
	}
	s.Nodes = append(s.Nodes, Node{
		ID: op.ID, ParentID: clonePtr(op.ParentID), Kind: NodeKind(op.Kind), Title: title,
		Aliases: aliasesFor(title, op.Aliases), Summary: []Fact{}, Entities: sliceEnd(Unique(op.Entities), maxEntities),
		Owners: []string{}, Mentions: []string{}, Status: NodeActive, Depth: depth,
		CreatedSequence: seq, UpdatedSequence: seq,
	})
	return len(s.Nodes) - 1, nil
}

func attach(s *Snapshot, op Op, ctx ApplyContext) error {
	id := op.UserMessageID
	if id != ctx.UserMessageID {
		return &Error{"attach_foreign_exchange", id}
	}
	n, err := live1(s, op.NodeID, "attach_to_nonlive")
	if err != nil {
		return err
	}
	if slices.Contains(s.Processed, id) || OwnerNodeOf(*s, id) != nil {
		return &Error{"owner_not_exactly_one", id}
	}
	n.Owners = append(n.Owners, id)
	bump(n, ctx.Sequence)
	s.Processed = append(s.Processed, id)
	s.Sequence[id] = ctx.Sequence
	if op.Noise {
		s.Noise = append(s.Noise, id)
		return nil
	}
	ents := sliceEnd(Unique(op.Entities), 8)
	s.Entities[id] = ents
	n.Entities = tail(Unique(slices.Concat(n.Entities, ents)), maxEntities)
	for _, mid := range Unique(op.Mentions) {
		if m := ByID(*s, mid); m != nil && m.Status != NodeMerged && m.ID != n.ID {
			m.Mentions = Unique(slices.Concat(m.Mentions, []string{id}))
			bump(m, ctx.Sequence)
		}
	}
	return nil
}

func patchSummary(n *Node, op Op, seq int) error {
	if len(Unique(op.Remove)) != len(op.Remove) || slices.ContainsFunc(op.Remove, func(i int) bool { return i >= len(n.Summary) }) {
		return &Error{Code: "invalid_fact_index"}
	}
	next := make([]Fact, 0, len(n.Summary)+len(op.Facts))
	for i, f := range n.Summary {
		if !slices.Contains(op.Remove, i) {
			next = append(next, f)
		}
	}
	next = append(next, op.Facts...)
	if len(next) > SummaryMaxFacts {
		return &Error{"summary_over_24_facts", n.ID}
	}
	n.Summary = next
	if len(op.Aliases) > 0 {
		n.Aliases = aliasesFor(n.Title, slices.Concat(n.Aliases, op.Aliases))
	}
	bump(n, seq)
	return nil
}

func mergeNodes(s *Snapshot, op Op, seq int) error {
	if op.From == op.Into {
		return &Error{Code: "self_merge"}
	}
	from, into := ByID(*s, op.From), ByID(*s, op.Into)
	if from == nil || into == nil || from.Status == NodeMerged || into.Status == NodeMerged {
		return &Error{Code: "merge_not_live"}
	}
	if Related(*s, op.From, op.Into) {
		return &Error{Code: "merge_ancestor_relation"}
	}
	facts := op.Summary
	if facts == nil {
		facts = tail(dedupeLast(slices.Concat(into.Summary, from.Summary), func(f Fact) string { return image(f) }), SummaryMaxFacts)
	}
	into.Owners = unionOrdered(s, into.Owners, from.Owners)
	into.Mentions = filter(Unique(slices.Concat(into.Mentions, from.Mentions)), func(id string) bool { return !slices.Contains(into.Owners, id) })
	into.Aliases = aliasesFor(into.Title, slices.Concat(into.Aliases, []string{from.Title}, from.Aliases))
	into.Entities = tail(Unique(slices.Concat(into.Entities, from.Entities)), maxEntities)
	into.Summary = facts
	bump(into, seq)
	for i := range s.Nodes {
		c := &s.Nodes[i]
		if pointsTo(c.ParentID, from.ID) && c.Status != NodeMerged {
			c.ParentID = new(into.ID)
			c.Revision++
		}
	}
	from.Status, from.MergedInto, from.ParentID = NodeMerged, new(into.ID), nil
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

func splitNode(s *Snapshot, op Op, seq int) error {
	n, err := live1(s, op.NodeID, "split_not_live")
	if err != nil {
		return err
	}
	if len(n.Owners) < SplitMinOwners {
		return &Error{"split_below_threshold", n.ID}
	}
	var all []string
	for _, p := range op.Parts {
		all = append(all, p.Owners...)
	}
	if len(Unique(all)) != len(all) || len(all) != len(n.Owners) ||
		slices.ContainsFunc(all, func(id string) bool { return !slices.Contains(n.Owners, id) }) {
		return &Error{"invalid_split_partition", n.ID}
	}
	for _, p := range op.Parts {
		var es []string
		for _, id := range p.Owners {
			es = append(es, s.Entities[id]...)
		}
		i, err := createNode(s, Op{ID: p.ID, Kind: string(p.Kind), Title: p.Title, Aliases: p.Aliases, Entities: sliceEnd(Unique(es), 30), ParentID: new(op.NodeID)}, seq)
		if err != nil {
			return err
		}
		c := &s.Nodes[i]
		c.Owners, c.Summary, c.Revision = unionOrdered(s, p.Owners), p.Facts, 1
	}
	n = ByID(*s, op.NodeID) // createNode may have moved s.Nodes.
	n.Owners = []string{}
	bump(n, seq)
	return RecomputeDepth(s)
}

func sameParent(a, b *string) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

func createParent(s *Snapshot, op Op, seq int) error {
	if len(Unique(op.MemberIDs)) < 2 {
		return &Error{Code: "invalid_parent_members"}
	}
	var entities []string
	var shared *string
	for i, id := range op.MemberIDs {
		m := ByID(*s, id)
		if m == nil || m.Status == NodeMerged {
			return &Error{Code: "invalid_parent_members"}
		}
		if i == 0 {
			shared = clonePtr(m.ParentID)
		}
		entities = append(entities, m.Entities...)
	}
	for _, id := range op.MemberIDs {
		if !sameParent(ByID(*s, id).ParentID, shared) {
			return &Error{Code: "parent_members_differ"}
		}
	}
	i, err := createNode(s, Op{ID: op.ID, Kind: op.Kind, Title: op.Title, Aliases: op.Aliases, Entities: sliceEnd(Unique(entities), 30), ParentID: shared}, seq)
	if err != nil {
		return err
	}
	p := &s.Nodes[i]
	p.Summary, p.Revision = op.Facts, 1
	// upstream: a member listed twice is re-parented and bumped twice.
	for _, id := range op.MemberIDs {
		m := ByID(*s, id)
		m.ParentID = new(op.ID)
		m.Revision++
	}
	return RecomputeDepth(s)
}

func addLink(s *Snapshot, op Op) error {
	a, b := ByID(*s, op.From), ByID(*s, op.To)
	if a == nil || b == nil || a.Status == NodeMerged || b.Status == NodeMerged || a.ID == b.ID {
		return &Error{Code: "invalid_link"}
	}
	kind := LinkKind(op.Kind)
	if kind == LinkGoverns && a.Kind != NodeRule {
		return &Error{Code: "governs_needs_rule_source"}
	}
	l := Link{From: op.From, To: op.To, Kind: kind, Evidence: op.Evidence, Confidence: op.Confidence, Revision: 1}
	k := LinkKeyOf(l)
	if i := slices.IndexFunc(s.Links, func(old Link) bool { return LinkKeyOf(old) == k }); i >= 0 {
		l.Revision = s.Links[i].Revision + 1
	}
	s.Links = append(filter(s.Links, func(old Link) bool { return LinkKeyOf(old) != k }), l)
	return nil
}

func hasChildren(s Snapshot, id string) bool {
	return slices.ContainsFunc(s.Nodes, func(n Node) bool { return n.Status != NodeMerged && pointsTo(n.ParentID, id) })
}

// deadChain returns id followed by every merged tombstone whose merge chain
// ends at it, in discovery order.
func deadChain(s Snapshot, id string) ([]string, map[string]bool) {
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

func removeNodes(s *Snapshot, dead map[string]bool) {
	s.Nodes = filter(s.Nodes, func(n Node) bool { return !dead[n.ID] })
	s.Links = filter(s.Links, func(l Link) bool { return !dead[l.From] && !dead[l.To] })
}

func applyOp(s *Snapshot, op Op, ctx ApplyContext) error {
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
	// The remaining operations all start with live1(node_id, "not_live").
	n, err := live1(s, op.NodeID, "not_live")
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
		kind := NodeKind(op.Kind)
		if kind == NodeRule && hasChildren(*s, n.ID) {
			return &Error{"rule_with_children", n.ID}
		}
		n.Kind = kind
		bump(n, seq)
		// A governs link needs a rule source.
		if kind != NodeRule {
			s.Links = filter(s.Links, func(l Link) bool { return l.Kind != LinkGoverns || l.From != n.ID })
		}
	case "set_parent":
		if op.ParentID != nil {
			p, err := live1(s, *op.ParentID, "invalid_parent")
			if err != nil {
				return err
			}
			if p.ID == n.ID || slices.ContainsFunc(Ancestors(*s, p.ID), func(a Node) bool { return a.ID == n.ID }) {
				return &Error{"parent_cycle", n.ID}
			}
		}
		n.ParentID = clonePtr(op.ParentID)
		bump(n, seq)
		return RecomputeDepth(s)
	case "set_title":
		title := jsstr.TrimSpace(op.Title)
		if title == "" {
			return &Error{Code: "empty_title"}
		}
		n.Title, n.Aliases = title, aliasesFor(title, op.Aliases)
		bump(n, seq)
	case "drop_node":
		if len(n.Owners) > 0 || hasChildren(*s, n.ID) {
			return &Error{"drop_nonempty_node", n.ID}
		}
		_, dead := deadChain(*s, n.ID)
		removeNodes(s, dead)
	}
	return nil
}

// OpEvidence returns the evidence an operation batch introduces, which the
// caller must be able to quote-check.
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

// image is JSON.stringify of a value made only of JSON types, which cannot fail.
func image(v any) string {
	b, err := jsstr.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("tree: marshal %T: %v", v, err))
	}
	return string(b)
}

func nodeImage(s Snapshot) map[string]string {
	out := make(map[string]string, len(s.Nodes))
	for _, n := range s.Nodes {
		out[n.ID] = image(n)
	}
	return out
}

func linkImage(s Snapshot) map[string]string {
	out := make(map[string]string, len(s.Links))
	for _, l := range s.Links {
		out[LinkKeyOf(l)] = image(l)
	}
	return out
}

func entry(op, user string, pre, post Snapshot) LogEntry {
	preNodes, postNodes, preLinks, postLinks := nodeImage(pre), nodeImage(post), linkImage(pre), linkImage(post)
	changedNode := func(n Node) bool {
		a, okA := preNodes[n.ID]
		b, okB := postNodes[n.ID]
		return okA != okB || a != b
	}
	changedLink := func(l Link) bool {
		k := LinkKeyOf(l)
		a, okA := preLinks[k]
		b, okB := postLinks[k]
		return okA != okB || a != b
	}
	side := func(s Snapshot) LogImage {
		nodes := filter(s.Nodes, changedNode)
		for i := range nodes {
			nodes[i] = cloneNode(nodes[i])
		}
		links := filter(s.Links, changedLink)
		for i := range links {
			links[i] = cloneLink(links[i])
		}
		noise := filter(s.Noise, func(x string) bool { return !slices.Contains(pre.Noise, x) || !slices.Contains(post.Noise, x) })
		return LogImage{Nodes: nodes, Links: links, Noise: noise}
	}
	return LogEntry{Op: op, UserMessageID: user, Before: side(pre), After: side(post)}
}

// ApplyOps applies a batch atomically to a copy of state and returns the new
// state, the touched node ids and one log entry per operation.
//
// Every op is first re-validated like Op.parse (failures wrap ErrSchema). The
// final state must then satisfy ValidateState; evidence introduced by the
// batch must cite processed exchanges not newer than ctx.Sequence; and when
// ctx.Texts is non-nil every quote must occur in its message text. Invariant
// violations are returned as *Error with upstream's code and detail.
func ApplyOps(state Snapshot, ops []Op, ctx ApplyContext) (Applied, error) {
	parsed := make([]Op, 0, len(ops))
	for _, op := range ops {
		b, err := op.MarshalJSON()
		if err != nil {
			return Applied{}, schemaError(err)
		}
		p, err := DecodeOp(b)
		if err != nil {
			return Applied{}, err
		}
		parsed = append(parsed, p)
	}
	s, log := Clone(state), make([]LogEntry, 0, len(parsed))
	for _, op := range parsed {
		pre := Clone(s)
		if err := applyOp(&s, op, ctx); err != nil {
			return Applied{}, err
		}
		log = append(log, entry(op.Op, ctx.UserMessageID, pre, s))
	}
	// Structural invariants hold for the whole state. The "no future evidence"
	// bound applies only to evidence this batch introduces: an exchange
	// reprocessed after later ones must not fail because the existing tree
	// already cites newer exchanges.
	if err := ValidateState(s); err != nil {
		return Applied{}, err
	}
	evidence := OpEvidence(parsed)
	for _, e := range evidence {
		if seq, ok := s.Sequence[e.UserMessageID]; !ok || seq > ctx.Sequence {
			return Applied{}, &Error{"invalid_or_future_evidence", e.UserMessageID}
		}
	}
	if ctx.Texts != nil {
		for _, e := range evidence {
			if text, ok := ctx.Texts[e.MessageID]; !ok || !jsstr.Includes(text, e.Quote) {
				return Applied{}, &Error{"quote_not_in_source", e.MessageID}
			}
		}
	}
	before, after := nodeImage(state), nodeImage(s)
	touched := []string{}
	for _, n := range s.Nodes {
		if b, ok := before[n.ID]; !ok || b != after[n.ID] {
			touched = append(touched, n.ID)
		}
	}
	return Applied{State: s, Touched: touched, Log: log}, nil
}
