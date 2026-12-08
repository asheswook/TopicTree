package tree

import (
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"knowledgetree/internal/jsstr"
	"knowledgetree/internal/tree/bm25"
)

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

// JS whitespace includes FEFF and NBSP but not NEL (U+0085).
const noiseSpace = `\x{0009}-\x{000D}\x{0020}\x{00A0}\x{1680}\x{2000}-\x{200A}\x{2028}\x{2029}\x{202F}\x{205F}\x{3000}\x{FEFF}`

var greeting = regexp.MustCompile(`(?i)^(?:ㅎㅇ|하이|안녕(?:하세요)?|hi|hello|hey|잘[` + noiseSpace + `]?지내(?:니|냐|요)?|굿(?:모닝|나잇)?|ㅇㅋ|ㅇㅇ|ㄱㄱ|ok|okay|thanks|감사(?:합니다)?|고마워)[` + noiseSpace + `?!.~ㅋㅎ…]*$`)

func IsNoise(text string) bool {
	t := strings.TrimFunc(text, jsstr.IsSpace)
	return jsstr.PointCount(t) <= 8 || greeting.MatchString(t)
}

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

func NormEntity(entity string) string {
	return jsstr.Remove(jsstr.Lower(entity), func(r rune) bool {
		return jsstr.IsSpace(r) || strings.ContainsRune(`·.,()'"“”‘’`, r)
	})
}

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

func MergeScore(cos, titleOverlap float64, shared int) float64 {
	return cos + 0.1*titleOverlap + 0.05*float64(min(shared, 3))
}

// IsMergeCandidate takes optional strict and loose cosine thresholds, in that order.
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

// RRF fuses ranked lists, breaking score ties by node ID.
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
		return strings.Compare(a, b)
	})
	return out
}

func KeywordRank(s TreeState, text string, limit ...int) []SearchHit {
	nodes := CandidateNodes(s)
	docs := make([]bm25.Doc, 0, len(nodes))
	for _, n := range nodes {
		docs = append(docs, bm25.Doc{ID: n.ID, Text: NodeText(n)})
	}
	scored := sliceLimit(bm25.New(docs).Scored(text), optional(limit, SearchLimit))
	out := make([]SearchHit, len(scored))
	for i, x := range scored {
		out[i] = SearchHit{ID: x.ID, Score: x.Score}
	}
	return out
}

func candidateIDSet(s TreeState) map[string]bool {
	ids := make(map[string]bool)
	for _, n := range CandidateNodes(s) {
		ids[n.ID] = true
	}
	return ids
}

// StructureIDs returns the previous exchange's owner and its candidate neighbors.
func StructureIDs(s TreeState) []string {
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

type CandidateRanking struct {
	Ranked    []string `json:"ranked"`
	Top       []string `json:"top"`
	Structure []string `json:"structure"`
}

func RRFCandidates(s TreeState, keyword, dense []SearchHit, limit ...int) CandidateRanking {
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
	return CandidateRanking{Ranked: ranked, Top: append([]string{}, sliceLimit(ranked, optional(limit, CandidateLimit))...), Structure: structure}
}

func ClefOption(index int) string { return "context_" + strconv.Itoa(index) }

func ClefCandidateText(s TreeState, n Node, chars ...int) string {
	var parts []string
	if n.Title != "" {
		parts = append(parts, n.Title)
	}
	if len(n.Aliases) > 0 {
		parts = append(parts, "("+strings.Join(sliceLimit(n.Aliases, 4), ", ")+")")
	}
	if n.ParentID != nil && *n.ParentID != "" {
		if parent := ByID(s, *n.ParentID); parent != nil && parent.Title != "" {
			parts = append(parts, "⊂ "+parent.Title)
		}
	}
	for _, f := range sliceLimit(n.Summary, 3) {
		if f.Text != "" {
			parts = append(parts, f.Text)
		}
	}
	return jsstr.Slice(strings.Join(parts, " · "), 0, optional(chars, 320))
}

func ClefCandidates(s TreeState, ids []string, chars ...int) []ClefCandidate {
	out := make([]ClefCandidate, 0, len(ids))
	for i, id := range ids {
		if n := ByID(s, id); n != nil {
			out = append(out, ClefCandidate{Option: ClefOption(i), Text: ClefCandidateText(s, *n, chars...)})
		}
	}
	return out
}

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

type Selection struct {
	IDs    []string `json:"ids"`
	Source string   `json:"source"`
}

type ClefPick struct {
	IDs        []string `json:"ids"`
	Confidence float64  `json:"confidence"`
}

type SelectionInput struct {
	RRF  []string  `json:"rrf"`
	Clef *ClefPick `json:"clef"`
	Aux  []string  `json:"aux"`
}

func SelectNodes(f SelectionInput, threshold ...float64) Selection {
	if f.Clef != nil && f.Clef.Confidence >= optional(threshold, ClefConfidence) && len(f.Clef.IDs) > 0 {
		return Selection{IDs: append([]string{}, f.Clef.IDs...), Source: "clef"}
	}
	if f.Aux != nil {
		return Selection{IDs: append([]string{}, f.Aux...), Source: "aux"}
	}
	return Selection{IDs: append([]string{}, sliceLimit(f.RRF, 3)...), Source: "rrf"}
}

func sliceLimit[T any](xs []T, end int) []T {
	if end < 0 {
		end += len(xs)
	}
	return xs[:max(0, min(end, len(xs)))]
}

func optional[T any](xs []T, fallback T) T {
	if len(xs) > 0 {
		return xs[0]
	}
	return fallback
}

func descendingScore(a, b float64) int {
	if a > b {
		return -1
	}
	if a < b {
		return 1
	}
	return 0
}
