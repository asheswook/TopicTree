package tree

import (
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/asheswook/topictree/internal/jsstr"
	"github.com/asheswook/topictree/internal/tree/bm25"
)

// Offline defaults from core.ts (not tuned).
const (
	Theta0         = 0.45
	MergeCos       = 0.8
	MergeCosLoose  = 0.7
	SweepCos       = 0.75
	ParentCos      = 0.7
	SplitMinOwners = 12
	SweepEvery     = 25
	MaxAncestors   = 3
	QueryChars     = 2000
)

// Theta is the depth-dependent descent threshold. Optional parameters are theta0, r, and D.
func Theta(depth int, params ...float64) float64 {
	theta0, r, d := Theta0, 0.5, 15.0
	if len(params) > 0 {
		theta0 = params[0]
	}
	if len(params) > 1 {
		r = params[1]
	}
	if len(params) > 2 {
		d = params[2]
	}
	return theta0 * math.Exp(r*float64(depth)/d)
}

// noiseSpace is the ECMAScript \s class: it includes U+FEFF and NBSP but not
// NEL (U+0085), unlike Go's \s or unicode.IsSpace.
const noiseSpace = `\x{0009}-\x{000D}\x{0020}\x{00A0}\x{1680}\x{2000}-\x{200A}\x{2028}\x{2029}\x{202F}\x{205F}\x{3000}\x{FEFF}`

var greeting = regexp.MustCompile(`(?i)^(?:ㅎㅇ|하이|안녕(?:하세요)?|hi|hello|hey|잘[` + noiseSpace + `]?지내(?:니|냐|요)?|굿(?:모닝|나잇)?|ㅇㅋ|ㅇㅇ|ㄱㄱ|ok|okay|thanks|감사(?:합니다)?|고마워)[` + noiseSpace + `?!.~ㅋㅎ…]*$`)

// IsNoise reports a greeting, an empty text or an acknowledgement of at most 8
// code points; such an exchange attaches to the previous exchange's node
// without an LLM.
func IsNoise(text string) bool {
	t := jsstr.TrimSpace(text)
	return jsstr.PointCount(t) <= 8 || greeting.MatchString(t)
}

// Cosine is the cosine similarity over a's length (missing b entries are 0),
// or 0 when either norm is 0 or NaN.
func Cosine(a, b []float64) float64 {
	var dot, na, nb float64
	for i, x := range a {
		var y float64
		if i < len(b) {
			y = b[i]
		}
		// JavaScript rounds multiplication before addition rather than fusing them.
		dot += float64(x * y)
		na += float64(x * x)
		nb += float64(y * y)
	}
	if na == 0 || nb == 0 || math.IsNaN(na) || math.IsNaN(nb) {
		return 0
	}
	return dot / math.Sqrt(na*nb)
}

// NormEntity lowercases an entity and removes whitespace and ·.,()'"“”‘’.
func NormEntity(entity string) string {
	return jsstr.Remove(jsstr.Lower(entity), func(r rune) bool {
		return jsstr.IsSpace(r) || strings.ContainsRune(`·.,()'"“”‘’`, r)
	})
}

// SharedEntities returns the normalised entities of a, of at least two code
// points, that also occur normalised in b, without repeats and in a's order.
func SharedEntities(a, b []string) []string {
	matching := make(map[string]bool, len(b))
	for _, entity := range b {
		if e := NormEntity(entity); jsstr.PointCount(e) >= 2 {
			matching[e] = true
		}
	}
	out := []string{}
	for _, entity := range a {
		if e := NormEntity(entity); matching[e] {
			out = append(out, e)
			delete(matching, e)
		}
	}
	return out
}

// MergeScore ranks merge pairs: cosine plus small bonuses for title overlap
// and up to three shared entities.
func MergeScore(cos, titleOverlap float64, shared int) float64 {
	// The conversions stop Go from fusing multiply-add, which JS never does.
	return cos + float64(0.1*titleOverlap) + float64(0.05*float64(min(shared, 3)))
}

// IsMergeCandidate reports cos >= strict, or cos >= loose with a shared
// entity. IsMergeCandidate takes optional strict and loose cosine thresholds, in that order.
func IsMergeCandidate(cos float64, shared int, thresholds ...float64) bool {
	strict, loose := MergeCos, MergeCosLoose
	if len(thresholds) > 0 {
		strict = thresholds[0]
	}
	if len(thresholds) > 1 {
		loose = thresholds[1]
	}
	return cos >= strict || (cos >= loose && shared >= 1)
}

// RRF is reciprocal rank fusion: each id scores the sum of 1/(61+rank) over
// the lists; ties break by id (localeCompare, see jsstr.CompareIDs).
func RRF(lists [][]string) []string {
	scores := make(map[string]float64)
	for _, list := range lists {
		for i, id := range list {
			scores[id] += 1 / float64(61+i)
		}
	}
	out := make([]string, 0, len(scores))
	for id := range scores {
		out = append(out, id)
	}
	slices.SortStableFunc(out, func(a, b string) int {
		if order := descendingScore(scores[a], scores[b]); order != 0 {
			return order
		}
		return jsstr.CompareIDs(a, b)
	})
	return out
}

// KeywordRank scores every candidate node's NodeText with BM25 and returns the
// first limit (default SearchLimit; negative counts from the end) in score order.
func KeywordRank(s Snapshot, text string, limit ...int) []SearchHit {
	nodes := CandidateNodes(s)
	docs := make([]bm25.Doc, 0, len(nodes))
	for _, n := range nodes {
		docs = append(docs, bm25.Doc{ID: n.ID, Text: NodeText(n)})
	}
	scored := sliceEnd(bm25.New(docs).Scored(text), optional(limit, SearchLimit))
	out := make([]SearchHit, len(scored))
	for i, x := range scored {
		out[i] = SearchHit{ID: x.ID, Score: x.Score}
	}
	return out
}

func candidateIDSet(s Snapshot) map[string]bool {
	ids := make(map[string]bool)
	for _, n := range CandidateNodes(s) {
		ids[n.ID] = true
	}
	return ids
}

// StructureIDs returns the previous exchange's owner and its candidate neighbors.
func StructureIDs(s Snapshot) []string {
	out := []string{}
	if len(s.Processed) == 0 || s.Processed[len(s.Processed)-1] == "" {
		return out
	}
	owner := OwnerNodeOf(s, s.Processed[len(s.Processed)-1])
	if owner == nil {
		return out
	}
	ids := []string{owner.ID}
	if owner.ParentID != nil && *owner.ParentID != "" {
		ids = append(ids, *owner.ParentID)
	}
	for _, n := range Children(s, owner.ID) {
		ids = append(ids, n.ID)
	}
	for _, l := range s.Links {
		if l.From == owner.ID {
			ids = append(ids, l.To)
		} else if l.To == owner.ID {
			ids = append(ids, l.From)
		}
	}
	cand := candidateIDSet(s)
	for _, id := range Unique(ids) {
		if cand[id] {
			out = append(out, id)
		}
	}
	return out
}

// CandidateRanking is the result of RRFCandidates.
type CandidateRanking struct {
	Ranked    []string `json:"ranked"`
	Top       []string `json:"top"`
	Structure []string `json:"structure"`
}

// RRFCandidates fuses the keyword, dense and structure rankings restricted to
// live candidates; Top is the first limit (default CandidateLimit) of Ranked.
func RRFCandidates(s Snapshot, keyword, dense []SearchHit, limit ...int) CandidateRanking {
	cand := candidateIDSet(s)
	filter := func(list []SearchHit) []string {
		ids := make([]string, 0, min(len(list), SearchLimit))
		for _, x := range list {
			if cand[x.ID] {
				ids = append(ids, x.ID)
				if len(ids) == SearchLimit {
					break
				}
			}
		}
		return ids
	}
	structure := StructureIDs(s)
	ranked := RRF([][]string{filter(keyword), filter(dense), structure})
	return CandidateRanking{Ranked: ranked, Top: append([]string{}, sliceEnd(ranked, optional(limit, CandidateLimit))...), Structure: structure}
}

// ClefOption is the Clef option name of the index-th candidate.
func ClefOption(index int) string { return "context_" + strconv.Itoa(index) }

// ClefCandidateText is the compact candidate text for Clef: title, the first
// four aliases, the parent title and the first three facts, joined with " · "
// and cut to chars UTF-16 units (default 320).
func ClefCandidateText(s Snapshot, n Node, chars ...int) string {
	var parts []string
	if n.Title != "" {
		parts = append(parts, n.Title)
	}
	if len(n.Aliases) > 0 {
		parts = append(parts, "("+strings.Join(sliceEnd(n.Aliases, 4), ", ")+")")
	}
	if n.ParentID != nil && *n.ParentID != "" {
		if parent := ByID(s, *n.ParentID); parent != nil && parent.Title != "" {
			parts = append(parts, "⊂ "+parent.Title)
		}
	}
	for _, f := range sliceEnd(n.Summary, 3) {
		if f.Text != "" {
			parts = append(parts, f.Text)
		}
	}
	return jsstr.Slice(strings.Join(parts, " · "), 0, optional(chars, 320))
}

// ClefCandidates builds Clef options for the ids that exist; option numbers
// are positions in ids, so a missing id leaves a gap.
func ClefCandidates(s Snapshot, ids []string, chars ...int) []ClefCandidate {
	out := make([]ClefCandidate, 0, len(ids))
	for i, id := range ids {
		if n := ByID(s, id); n != nil {
			out = append(out, ClefCandidate{Option: ClefOption(i), Text: ClefCandidateText(s, *n, chars...)})
		}
	}
	return out
}

// ClefChoiceIDs maps a raw Clef choice to node ids: "context_i" gives ids[i];
// "uncertain" or an unknown choice gives an empty slice.
func ClefChoiceIDs(choice string, ids []string) []string {
	index, ok := strings.CutPrefix(choice, "context_")
	if !ok || index == "" {
		return []string{}
	}
	for _, c := range index {
		if c < '0' || c > '9' {
			return []string{}
		}
	}
	i, err := strconv.Atoi(index)
	if err != nil || i >= len(ids) || ids[i] == "" {
		return []string{}
	}
	return []string{ids[i]}
}

// Selection is the node choice for delivery; Source is "clef", "aux" or "rrf".
type Selection struct {
	IDs    []string `json:"ids"`
	Source string   `json:"source"`
}

// ClefPick is a Clef answer mapped to node ids.
type ClefPick struct {
	IDs        []string `json:"ids"`
	Confidence float64  `json:"confidence"`
}

// SelectionInput holds the three sources SelectNodes chooses between. A nil
// Clef or Aux means that source failed or was not asked; a non-nil empty Aux
// is a valid "no node" answer.
type SelectionInput struct {
	RRF  []string  `json:"rrf"`
	Clef *ClefPick `json:"clef"`
	Aux  []string  `json:"aux"`
}

// SelectNodes picks Clef's nodes when its confidence reaches threshold
// (default ClefConfidence) and it chose a node, otherwise the auxiliary
// model's pick, otherwise the RRF top 3.
func SelectNodes(f SelectionInput, threshold ...float64) Selection {
	if f.Clef != nil && f.Clef.Confidence >= optional(threshold, ClefConfidence) && len(f.Clef.IDs) > 0 {
		return Selection{IDs: append([]string{}, f.Clef.IDs...), Source: "clef"}
	}
	if f.Aux != nil {
		return Selection{IDs: append([]string{}, f.Aux...), Source: "aux"}
	}
	return Selection{IDs: append([]string{}, sliceEnd(f.RRF, 3)...), Source: "rrf"}
}

// tail is xs.slice(-n) for n > 0.
func tail[T any](xs []T, n int) []T { return xs[max(0, len(xs)-n):] }

// sliceEnd is xs.slice(0, end), including a negative end counted from the back.
func sliceEnd[T any](xs []T, end int) []T {
	if end < 0 {
		end += len(xs)
	}
	return xs[:max(0, min(end, len(xs)))]
}

// optional returns the first optional argument or the upstream default.
func optional[T any](xs []T, fallback T) T {
	if len(xs) > 0 {
		return xs[0]
	}
	return fallback
}

// descendingScore orders b - a for a stable sort; NaN compares equal, as
// NaN || ... falls through to the tie-breaker upstream.
func descendingScore(a, b float64) int {
	if a > b {
		return -1
	}
	if a < b {
		return 1
	}
	return 0
}
