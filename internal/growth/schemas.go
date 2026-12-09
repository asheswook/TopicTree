package growth

import (
	"github.com/asheswook/topictree/internal/fncall"
)

// LLM schemas, identical to upstream's zod schemas (knowledge-tree-growth.ts).
var (
	lEvidenceSchema = fncall.Object(
		fncall.Field{Name: "message_id", Schema: fncall.String()},
		fncall.Field{Name: "quote", Schema: fncall.String().Min(1).Max(400)},
	)
	lFactSchema = fncall.Object(
		fncall.Field{Name: "text", Schema: fncall.String().Min(1).Max(500)},
		fncall.Field{Name: "evidence", Schema: fncall.Array(lEvidenceSchema).Min(1).Max(2)},
	)
	kindSchema    = fncall.Enum("topic", "rule", "event")
	aliasesSchema = fncall.Array(fncall.String().Max(80)).Max(6)
	rationale     = fncall.Field{Name: "rationale", Schema: fncall.String().Max(300)}

	attachSchema = fncall.Object(
		fncall.Field{Name: "action", Schema: fncall.Enum("attach", "create")},
		fncall.Field{Name: "owner_id", Schema: fncall.Nullable(fncall.String())},
		fncall.Field{Name: "parent_id", Schema: fncall.Nullable(fncall.String())},
		fncall.Field{Name: "title", Schema: fncall.String().Max(160)},
		fncall.Field{Name: "kind", Schema: kindSchema},
		fncall.Field{Name: "aliases", Schema: aliasesSchema},
		fncall.Field{Name: "entities", Schema: fncall.Array(fncall.String().Max(60)).Max(8)},
		fncall.Field{Name: "mentions", Schema: fncall.Array(fncall.String()).Max(3)},
		rationale,
	)
	patchSchema = fncall.Object(
		fncall.Field{Name: "remove_fact_indexes", Schema: fncall.Array(fncall.Int().Min(0)).Max(12)},
		fncall.Field{Name: "facts", Schema: fncall.Array(lFactSchema).Max(3)},
		fncall.Field{Name: "add_aliases", Schema: fncall.Array(fncall.String().Max(80)).Max(4)},
		rationale,
	)
	rewriteSchema = fncall.Object(
		fncall.Field{Name: "facts", Schema: fncall.Array(lFactSchema).Min(1).Max(8)},
		rationale,
	)
	sameSchema = fncall.Object(
		fncall.Field{Name: "same_topic", Schema: fncall.Boolean()},
		rationale,
	)
	mergeSummarySchema = fncall.Object(
		fncall.Field{Name: "title", Schema: fncall.String().Min(1).Max(160)},
		fncall.Field{Name: "aliases", Schema: aliasesSchema},
		fncall.Field{Name: "facts", Schema: fncall.Array(lFactSchema).Min(1).Max(12)},
	)
	splitConfirmSchema = fncall.Object(
		fncall.Field{Name: "split", Schema: fncall.Boolean()},
		rationale,
		fncall.Field{Name: "parts", Schema: fncall.Array(fncall.Object(
			fncall.Field{Name: "cluster", Schema: fncall.Int().Min(0)},
			fncall.Field{Name: "title", Schema: fncall.String().Max(160)},
			fncall.Field{Name: "kind", Schema: kindSchema},
			fncall.Field{Name: "aliases", Schema: aliasesSchema},
			fncall.Field{Name: "facts", Schema: fncall.Array(lFactSchema).Max(3)},
		)).Max(3)},
	)
	parentConfirmSchema = fncall.Object(
		fncall.Field{Name: "share_parent", Schema: fncall.Boolean()},
		fncall.Field{Name: "title", Schema: fncall.String().Max(160)},
		fncall.Field{Name: "aliases", Schema: aliasesSchema},
		fncall.Field{Name: "facts", Schema: fncall.Array(lFactSchema).Max(5)},
		rationale,
	)
	linkConfirmSchema = fncall.Object(
		fncall.Field{Name: "decisions", Schema: fncall.Array(fncall.Object(
			fncall.Field{Name: "index", Schema: fncall.Int().Min(0)},
			fncall.Field{Name: "link", Schema: fncall.Boolean()},
		)).Max(10)},
	)
)

// Schemas returns every tool schema growth sends, by tool name.
func Schemas() map[string]*fncall.Schema {
	return map[string]*fncall.Schema{
		"tree_attach":           attachSchema,
		"tree_summary_patch":    patchSchema,
		"tree_ancestor_summary": rewriteSchema,
		"tree_same_topic":       sameSchema,
		"tree_merge_summary":    mergeSummarySchema,
		"tree_split_confirm":    splitConfirmSchema,
		"tree_parent_theme":     parentConfirmSchema,
		"tree_link_confirm":     linkConfirmSchema,
	}
}

type lEvidence struct {
	MessageID string `json:"message_id"`
	Quote     string `json:"quote"`
}

type lFact struct {
	Text     string      `json:"text"`
	Evidence []lEvidence `json:"evidence"`
}

type attachAnswer struct {
	Action    string   `json:"action"`
	OwnerID   *string  `json:"owner_id"`
	ParentID  *string  `json:"parent_id"`
	Title     string   `json:"title"`
	Kind      string   `json:"kind"`
	Aliases   []string `json:"aliases"`
	Entities  []string `json:"entities"`
	Mentions  []string `json:"mentions"`
	Rationale string   `json:"rationale"`
}

type patchAnswer struct {
	RemoveFactIndexes []int    `json:"remove_fact_indexes"`
	Facts             []lFact  `json:"facts"`
	AddAliases        []string `json:"add_aliases"`
	Rationale         string   `json:"rationale"`
}

type rewriteAnswer struct {
	Facts     []lFact `json:"facts"`
	Rationale string  `json:"rationale"`
}

type sameAnswer struct {
	SameTopic bool   `json:"same_topic"`
	Rationale string `json:"rationale"`
}

type mergeSummaryAnswer struct {
	Title   string   `json:"title"`
	Aliases []string `json:"aliases"`
	Facts   []lFact  `json:"facts"`
}

type splitPartAnswer struct {
	Cluster int      `json:"cluster"`
	Title   string   `json:"title"`
	Kind    string   `json:"kind"`
	Aliases []string `json:"aliases"`
	Facts   []lFact  `json:"facts"`
}

type splitAnswer struct {
	Split     bool              `json:"split"`
	Rationale string            `json:"rationale"`
	Parts     []splitPartAnswer `json:"parts"`
}

type parentAnswer struct {
	ShareParent bool     `json:"share_parent"`
	Title       string   `json:"title"`
	Aliases     []string `json:"aliases"`
	Facts       []lFact  `json:"facts"`
	Rationale   string   `json:"rationale"`
}

type linkDecision struct {
	Index int  `json:"index"`
	Link  bool `json:"link"`
}

type linkAnswer struct {
	Decisions []linkDecision `json:"decisions"`
}
