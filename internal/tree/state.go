// Package tree is the pure knowledge tree: its data model (schema.ts), the
// rules, candidate generation and selection helpers (core.ts) and exchange
// removal (forget.ts). It does no I/O.
//
// Functions that change a tree take a Snapshot by value, work on a deep copy
// and either return a new valid state or an error. Invariant violations are
// *Error values carrying upstream's TreeError code.
package tree

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"strings"

	"github.com/asheswook/topictree/internal/jsstr"
)

// Error is an invariant violation (upstream TreeError). Code is a stable
// machine-readable code such as "parent_cycle"; Detail is usually the
// offending node or exchange id and may be empty.
type Error struct{ Code, Detail string }

// Error returns "code:detail", or "code" when Detail is empty, exactly like
// upstream's TreeError message.
func (e *Error) Error() string {
	if e.Detail != "" {
		return e.Code + ":" + e.Detail
	}
	return e.Code
}

const (
	maxAliases  = 16
	maxEntities = 40
)

// Unique returns xs without repeated elements, keeping first occurrences.
func Unique[T comparable](xs []T) []T {
	out := make([]T, 0, len(xs))
	seen := make(map[T]bool, len(xs))
	for _, x := range xs {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

// EmptyState returns a tree with no nodes, links or exchanges.
func EmptyState() Snapshot {
	return Snapshot{Nodes: []Node{}, Links: []Link{}, Processed: []string{}, Sequence: map[string]int{}, Noise: []string{}, Entities: map[string][]string{}}
}

func clonePtr[T any](x *T) *T {
	if x == nil {
		return nil
	}
	return new(*x)
}

func cloneFacts(fs []Fact) []Fact {
	out := slices.Clone(fs)
	for i := range out {
		out[i].Evidence = slices.Clone(out[i].Evidence)
	}
	return out
}

func cloneNode(n Node) Node {
	n.ParentID, n.MergedInto, n.EmbeddedSHA256 = clonePtr(n.ParentID), clonePtr(n.MergedInto), clonePtr(n.EmbeddedSHA256)
	n.Aliases, n.Entities, n.Owners, n.Mentions = slices.Clone(n.Aliases), slices.Clone(n.Entities), slices.Clone(n.Owners), slices.Clone(n.Mentions)
	n.Summary = cloneFacts(n.Summary)
	return n
}

func cloneLink(l Link) Link {
	l.Evidence = slices.Clone(l.Evidence)
	return l
}

// Clone returns a deep copy of s (upstream structuredClone).
func (s Snapshot) Clone() Snapshot {
	s.Nodes, s.Links = slices.Clone(s.Nodes), slices.Clone(s.Links)
	for i := range s.Nodes {
		s.Nodes[i] = cloneNode(s.Nodes[i])
	}
	for i := range s.Links {
		s.Links[i] = cloneLink(s.Links[i])
	}
	s.Processed, s.Noise, s.Sequence, s.Entities = slices.Clone(s.Processed), slices.Clone(s.Noise), maps.Clone(s.Sequence), maps.Clone(s.Entities)
	for id, es := range s.Entities {
		s.Entities[id] = slices.Clone(es)
	}
	return s
}

func filter[T any](xs []T, keep func(T) bool) []T {
	out := make([]T, 0, len(xs))
	for _, x := range xs {
		if keep(x) {
			out = append(out, x)
		}
	}
	return out
}

// Live returns every node that is not merged.
func (s Snapshot) Live() []Node {
	return filter(s.Nodes, func(n Node) bool { return n.Status != NodeMerged })
}

// Node returns the node with id, a pointer into s.Nodes, or nil.
func (s Snapshot) Node(id string) *Node {
	for i := range s.Nodes {
		if s.Nodes[i].ID == id {
			return &s.Nodes[i]
		}
	}
	return nil
}

// Children returns the live nodes whose parent is id.
func (s Snapshot) Children(id string) []Node {
	return filter(s.Nodes, func(n Node) bool { return n.Status != NodeMerged && pointsTo(n.ParentID, id) })
}

func pointsTo(p *string, id string) bool { return p != nil && *p == id }

// nonempty is JavaScript truthiness of a nullable id.
func nonempty(p *string) bool { return p != nil && *p != "" }

// Ancestors returns the parent chain of id, nearest first, at most 64 nodes.
func (s Snapshot) Ancestors(id string) []Node {
	out := []Node{}
	n := s.Node(id)
	for n != nil && nonempty(n.ParentID) && len(out) < 64 {
		n = s.Node(*n.ParentID)
		if n != nil {
			out = append(out, *n)
		}
	}
	return out
}

// Descendants returns every live node below id, depth-first from the last child.
func (s Snapshot) Descendants(id string) []Node {
	out, stack, seen := []Node{}, []string{id}, map[string]bool{}
	for len(stack) != 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, c := range s.Children(cur) {
			if seen[c.ID] {
				continue
			}
			seen[c.ID] = true
			out, stack = append(out, c), append(stack, c.ID)
		}
	}
	return out
}

// Root returns the topmost ancestor of id, or id itself.
func (s Snapshot) Root(id string) string {
	if as := s.Ancestors(id); len(as) > 0 {
		return as[len(as)-1].ID
	}
	return id
}

// Related reports whether one of a and b is an ancestor of the other.
func (s Snapshot) Related(a, b string) bool {
	isID := func(id string) func(Node) bool { return func(n Node) bool { return n.ID == id } }
	return slices.ContainsFunc(s.Ancestors(a), isID(b)) || slices.ContainsFunc(s.Ancestors(b), isID(a))
}

// Members returns the exchanges a node delivers: its own owners and mentions
// followed by those of all live descendants.
func (s Snapshot) Members(n Node) []string {
	out := slices.Concat(n.Owners, n.Mentions)
	for _, d := range s.Descendants(n.ID) {
		out = append(out, d.Owners...)
		out = append(out, d.Mentions...)
	}
	return Unique(out)
}

// OwnerNode returns the first node (merged or not) owning the exchange, or nil.
func (s Snapshot) OwnerNode(exchange string) *Node {
	for i := range s.Nodes {
		if slices.Contains(s.Nodes[i].Owners, exchange) {
			return &s.Nodes[i]
		}
	}
	return nil
}

// NoiseOnly reports whether the node owns exchanges and all of them are noise.
func (s Snapshot) NoiseOnly(n Node) bool {
	return len(n.Owners) > 0 && !slices.ContainsFunc(n.Owners, func(o string) bool { return !slices.Contains(s.Noise, o) })
}

// CandidateNodes returns the search and selection candidates: all live nodes,
// parents included, except nodes that only hold greetings.
func (s Snapshot) CandidateNodes() []Node {
	return filter(s.Nodes, func(n Node) bool { return n.Status != NodeMerged && !s.NoiseOnly(n) })
}

// NodeText joins the title, aliases and summary fact texts with newlines.
func NodeText(n Node) string {
	parts := append([]string{n.Title}, n.Aliases...)
	for _, f := range n.Summary {
		parts = append(parts, f.Text)
	}
	return strings.Join(parts, "\n")
}

// EmbedText is the text embedded for a node: NodeText cut to 4000 UTF-16 units.
func EmbedText(n Node) string { return jsstr.Slice(NodeText(n), 0, 4000) }

// SHA256Hex hashes the UTF-8 encoding of text (lone surrogates become U+FFFD,
// as TextEncoder does) and returns lowercase hex.
func SHA256Hex(text string) string {
	sum := sha256.Sum256([]byte(jsstr.ToUTF8(text)))
	return hex.EncodeToString(sum[:])
}

// nodeIndex maps ids to nodes; like new Map(...) upstream, the last node of a
// duplicated id wins.
func nodeIndex(s Snapshot) map[string]*Node {
	ids := make(map[string]*Node, len(s.Nodes))
	for i := range s.Nodes {
		ids[s.Nodes[i].ID] = &s.Nodes[i]
	}
	return ids
}

// RecomputeDepth sets every node's Depth from its parent chain in place. It
// returns parent_cycle or missing_parent errors without restoring depths
// already written.
func RecomputeDepth(s *Snapshot) error {
	ids := nodeIndex(*s)
	for i := range s.Nodes {
		n := &s.Nodes[i]
		d, seen := 0, map[string]bool{n.ID: true}
		for cur := n.ParentID; nonempty(cur); {
			if seen[*cur] {
				return &Error{"parent_cycle", n.ID}
			}
			seen[*cur] = true
			p := ids[*cur]
			if p == nil {
				return &Error{"missing_parent", *cur}
			}
			d++
			cur = p.ParentID
		}
		n.Depth = d
	}
	return nil
}
