// Package tree implements the knowledge tree's state, operations, and scoring rules without I/O.
package tree

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"strings"

	"knowledgetree/internal/jsstr"
)

type TreeError struct{ Code, Detail string }

func (e *TreeError) Error() string {
	if e.Detail != "" {
		return e.Code + ":" + e.Detail
	}
	return e.Code
}

const (
	maxAliases  = 16
	maxEntities = 40
)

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

func EmptyState() TreeState {
	return TreeState{Nodes: []Node{}, Links: []Link{}, Processed: []string{}, Sequence: map[string]int{}, Noise: []string{}, Entities: map[string][]string{}}
}

func clonePtr[T any](x *T) *T {
	if x == nil {
		return nil
	}
	v := *x
	return &v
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
func cloneLink(l Link) Link { l.Evidence = slices.Clone(l.Evidence); return l }
func Clone(s TreeState) TreeState {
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

func Live(s TreeState) []Node {
	return filter(s.Nodes, func(n Node) bool { return n.Status != "merged" })
}
func ByID(s TreeState, id string) *Node {
	for i := range s.Nodes {
		if s.Nodes[i].ID == id {
			return &s.Nodes[i]
		}
	}
	return nil
}
func Children(s TreeState, id string) []Node {
	return filter(s.Nodes, func(n Node) bool { return n.Status != "merged" && pointsTo(n.ParentID, id) })
}
func pointsTo(p *string, id string) bool { return p != nil && *p == id }
func nonempty(p *string) bool            { return p != nil && *p != "" }
func Ancestors(s TreeState, id string) []Node {
	out := []Node{}
	n := ByID(s, id)
	for n != nil && nonempty(n.ParentID) && len(out) < 64 {
		n = ByID(s, *n.ParentID)
		if n != nil {
			out = append(out, *n)
		}
	}
	return out
}
func Descendants(s TreeState, id string) []Node {
	out, stack, seen := []Node{}, []string{id}, map[string]bool{}
	for len(stack) != 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, c := range Children(s, cur) {
			if seen[c.ID] {
				continue
			}
			seen[c.ID] = true
			out, stack = append(out, c), append(stack, c.ID)
		}
	}
	return out
}
func RootOf(s TreeState, id string) string {
	if as := Ancestors(s, id); len(as) > 0 {
		return as[len(as)-1].ID
	}
	return id
}
func Related(s TreeState, a, b string) bool {
	for _, n := range Ancestors(s, a) {
		if n.ID == b {
			return true
		}
	}
	for _, n := range Ancestors(s, b) {
		if n.ID == a {
			return true
		}
	}
	return false
}
func Members(s TreeState, n Node) []string {
	out := append(append([]string{}, n.Owners...), n.Mentions...)
	for _, d := range Descendants(s, n.ID) {
		out = append(out, d.Owners...)
		out = append(out, d.Mentions...)
	}
	return Unique(out)
}
func OwnerNodeOf(s TreeState, exchange string) *Node {
	for i := range s.Nodes {
		if slices.Contains(s.Nodes[i].Owners, exchange) {
			return &s.Nodes[i]
		}
	}
	return nil
}
func NoiseOnly(s TreeState, n Node) bool {
	for _, o := range n.Owners {
		if !slices.Contains(s.Noise, o) {
			return false
		}
	}
	return len(n.Owners) > 0
}
func CandidateNodes(s TreeState) []Node {
	return filter(s.Nodes, func(n Node) bool { return n.Status != "merged" && !NoiseOnly(s, n) })
}
func NodeText(n Node) string {
	parts := append([]string{n.Title}, n.Aliases...)
	for _, f := range n.Summary {
		parts = append(parts, f.Text)
	}
	return strings.Join(parts, "\n")
}
func EmbedText(n Node) string { return jsstr.Slice(NodeText(n), 0, 4000) }
func SHA256Hex(text string) string {
	sum := sha256.Sum256([]byte(jsstr.ToUTF8(text)))
	return hex.EncodeToString(sum[:])
}
func nodeIndex(s TreeState) map[string]*Node {
	ids := make(map[string]*Node, len(s.Nodes))
	for i := range s.Nodes {
		ids[s.Nodes[i].ID] = &s.Nodes[i]
	}
	return ids
}
func RecomputeDepth(s *TreeState) error {
	ids := nodeIndex(*s)
	for i := range s.Nodes {
		n := &s.Nodes[i]
		d, seen := 0, map[string]bool{n.ID: true}
		for cur := n.ParentID; nonempty(cur); {
			if seen[*cur] {
				return &TreeError{"parent_cycle", n.ID}
			}
			seen[*cur] = true
			p := ids[*cur]
			if p == nil {
				return &TreeError{"missing_parent", *cur}
			}
			d++
			cur = p.ParentID
		}
		n.Depth = d
	}
	return nil
}
