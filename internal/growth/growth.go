// Package growth grows the knowledge tree with one exchange (upstream
// knowledge-tree-growth.ts growExchange):
//
//	noise → top-down descent + BM25 + previous node candidates → attach/create (LLM)
//	→ summary patch + ancestor rewrites → code-generated merge candidates (LLM yes/no)
//	→ split (≥12 owners, clustering + LLM confirm) → cross links
//	→ every tree.SweepEvery exchanges: sweep merges + RAPTOR parents.
//
// Every step produces ops that are applied locally with tree.ApplyOps and then
// by the store, atomically, with expected revisions. Optional steps whose
// model answers cannot be validated are skipped, never fatal.
package growth

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/asheswook/topictree/internal/fncall"
	"github.com/asheswook/topictree/internal/jsstr"
	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
)

// EmbedFunc embeds texts (bge-m3): one vector of
// tree.KnowledgeEmbeddingDimensions numbers per text, in order.
// (*embed.Client).Embed is one.
type EmbedFunc func(ctx context.Context, texts []string) ([][]float64, error)

// Grower grows trees with a node embedder and a decision model. It is safe
// for concurrent use by Grow calls on different workspaces.
type Grower struct {
	embed EmbedFunc
	model fncall.Model
	// newID returns new node ids; nil means tree.NewUUID (tests set it).
	newID func() string
}

// New returns a Grower that embeds node texts (bge-m3) with embed and asks
// its decisions to model. Both are required: growth compares node vectors
// at every step, so there is no growth without an embedder.
func New(embed EmbedFunc, model fncall.Model) (*Grower, error) {
	if embed == nil || model == nil {
		return nil, errors.New("growth: an embedder and a model are required")
	}
	return &Grower{embed: embed, model: model}, nil
}

// Count is one counter of Result.Ops.
type Count struct {
	Name string
	N    int
}

// Counts are named counters in first-use order (upstream's ops record).
type Counts []Count

func (c *Counts) add(name string, n int) {
	for i := range *c {
		if (*c)[i].Name == name {
			(*c)[i].N += n
			return
		}
	}
	*c = append(*c, Count{name, n})
}

// Get returns the counter name, or 0.
func (c Counts) Get(name string) int {
	for _, x := range c {
		if x.Name == name {
			return x.N
		}
	}
	return 0
}

// Result is upstream's GrowthLog plus the tree after growth.
type Result struct {
	// Node owns the exchange after growth ("" if none).
	Node    string
	Created bool
	Noise   bool
	Ops     Counts
	// LLM is the number of model decisions asked.
	LLM int
	// State is the tree after every committed step.
	State tree.Snapshot
}

type sourceText struct{ exchange, text string }

// run is upstream's Ctx.
type run struct {
	g     *Grower
	ws    store.Workspace
	s     *tree.Snapshot
	user  string
	seq   int
	index int
	texts map[string]sourceText
	ex    map[string]tree.ExchangeSource
	vec   map[string][]float64
	exVec map[string][]float64
	ops   Counts
	llm   int
	newID func() string
	memo  map[string]int
}

// Grow grows the tree of ws, whose current state is snapshot, with the
// exchange of user message user at message sequence seq. memo is the
// rejected-pair and split/parent memo; Grow updates it in place and the
// caller persists it.
//
// Model and store errors other than validation failures of optional steps
// end the job and are returned as they are: a store error wrapping
// store.ErrStaleRevision means another writer changed a node Grow read. When
// ctx ends, the error satisfies errors.Is(err, ctx.Err()). Steps committed
// before an error stay committed.
func (g *Grower) Grow(ctx context.Context, ws store.Workspace, snapshot tree.Snapshot, memo map[string]int, user string, seq int) (Result, error) {
	s := snapshot.Clone()
	c := &run{
		g: g, ws: ws, s: &s, user: user, seq: seq, index: len(s.Processed),
		texts: map[string]sourceText{}, ex: map[string]tree.ExchangeSource{}, vec: map[string][]float64{}, exVec: map[string][]float64{},
		newID: g.newID, memo: memo,
	}
	if c.newID == nil {
		c.newID = tree.NewUUID
	}
	if c.memo == nil {
		c.memo = map[string]int{}
	}
	r, err := c.grow(ctx)
	r.State = *c.s
	if err != nil && ctx.Err() != nil && !errors.Is(err, ctx.Err()) {
		err = fmt.Errorf("growth: %w (%v)", ctx.Err(), err)
	}
	return r, err
}

func (c *run) result(node string, created, noise bool) Result {
	return Result{Node: node, Created: created, Noise: noise, Ops: c.ops, LLM: c.llm}
}

func (c *run) ownerOf(id string) string {
	if n := c.s.OwnerNode(id); n != nil {
		return n.ID
	}
	return ""
}

func (c *run) grow(ctx context.Context) (Result, error) {
	s := c.s
	if slices.Contains(s.Processed, c.user) {
		r := c.result(c.ownerOf(c.user), false, false)
		r.Ops = Counts{{"already", 1}}
		return r, nil
	}
	if err := c.loadSources(ctx, append([]string{c.user}, tail(s.Processed, 3)...)); err != nil {
		return Result{}, err
	}
	ex, ok := c.ex[c.user]
	// Retention decisions (deleted memory, deny_turn/deny_task) exclude the
	// exchange from knowledge: nothing to grow.
	if !ok || !ex.Allowed {
		return Result{Ops: Counts{{"excluded", 1}}}, nil
	}
	userText := c.userText()
	// Load stored node vectors once; missing or stale ones are refreshed lazily.
	stored, err := c.ws.ReadVectors(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	for _, v := range stored {
		if n := s.Node(v.ID); n != nil && n.EmbeddedSHA256 != nil && *n.EmbeddedSHA256 == v.SHA256 {
			c.vec[v.ID] = v.Vector
		}
	}
	if tree.IsNoise(userText) {
		var prevNode *tree.Node
		if len(s.Processed) > 0 {
			prevNode = s.OwnerNode(s.Processed[len(s.Processed)-1])
		}
		var ops []tree.Op
		var expect []string
		if prevNode != nil && prevNode.Status != tree.NodeMerged {
			ops = []tree.Op{{Op: tree.OpAttach, NodeID: prevNode.ID, UserMessageID: c.user, Noise: true}}
		} else {
			id := c.newID()
			title := jsstr.Slice(jsstr.TrimSpace(userText), 0, 40)
			if title == "" {
				title = "(빈 입력)"
			}
			ops = []tree.Op{{Op: tree.OpCreateNode, ID: id, Kind: string(tree.NodeTopic), Title: title}, {Op: tree.OpAttach, NodeID: id, UserMessageID: c.user, Noise: true}}
		}
		if prevNode != nil {
			expect = []string{prevNode.ID}
		}
		// upstream ignores whether the noise batch was applied.
		if _, err := c.commit(ctx, "noise", ops, expect); err != nil {
			return Result{}, err
		}
		r := c.result(c.ownerOf(c.user), prevNode == nil, true)
		r.Ops, r.LLM = Counts{{"noise", 1}}, 0
		return r, nil
	}
	ins, err := c.insert(ctx)
	if err != nil {
		return Result{}, err
	}
	target := ins.target
	if err := c.refreshVecs(ctx); err != nil {
		return Result{}, err
	}
	if err := c.summaries(ctx, target); err != nil {
		return Result{}, err
	}
	if err := c.refreshVecs(ctx); err != nil {
		return Result{}, err
	}
	if cands := tree.MergeCandidates(*s, target, c.vecOf); len(cands) > 0 {
		c.ops.add("merge_candidates", len(cands))
		if err := c.confirmMerges(ctx, cands, 3); err != nil {
			return Result{}, err
		}
	}
	target = cmpOr(c.ownerOf(c.user), target)
	if err := c.maybeSplit(ctx, target); err != nil {
		return Result{}, err
	}
	target = cmpOr(c.ownerOf(c.user), target)
	if err := c.links(ctx, target, ins.created, ins.entities); err != nil {
		return Result{}, err
	}
	if (c.index+1)%tree.SweepEvery == 0 {
		if err := c.periodic(ctx); err != nil {
			return Result{}, err
		}
	}
	if err := c.refreshVecs(ctx); err != nil {
		return Result{}, err
	}
	return c.result(cmpOr(c.ownerOf(c.user), target), ins.created, false), nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func tail[T any](xs []T, n int) []T { return xs[max(0, len(xs)-n):] }

func head[T any](xs []T, n int) []T { return xs[:min(n, len(xs))] }

// orEmpty writes a nil slice as [] rather than null.
func orEmpty[T any](xs []T) []T {
	if xs == nil {
		return []T{}
	}
	return xs
}

func (c *run) vecOf(id string) []float64 { return c.vec[id] }

// userText joins the user messages of the current exchange.
func (c *run) userText() string {
	var users []string
	for _, m := range c.ex[c.user].Messages {
		if m.Role == tree.RoleUser {
			users = append(users, m.Text)
		}
	}
	return strings.Join(users, "\n")
}

func (c *run) setText(id string, t sourceText) { c.texts[id] = t }

// inherit registers the quotes of existing evidence as quotable texts.
func (c *run) inherit(facts []tree.Fact) {
	for _, f := range facts {
		for _, e := range f.Evidence {
			if _, ok := c.texts[e.MessageID]; !ok {
				c.setText(e.MessageID, sourceText{e.UserMessageID, e.Quote})
			}
		}
	}
}

func (c *run) loadSources(ctx context.Context, ids []string) error {
	var missing []string
	for _, id := range tree.Unique(ids) {
		if _, ok := c.ex[id]; !ok {
			missing = append(missing, id)
		}
	}
	for i := 0; i < len(missing); i += 64 {
		r, err := c.ws.ReadSources(ctx, missing[i:min(i+64, len(missing))])
		if err != nil {
			return err
		}
		for _, e := range r {
			c.ex[e.UserMessageID] = e
			for _, m := range e.Messages {
				c.setText(m.MessageID, sourceText{e.UserMessageID, m.Text})
			}
		}
	}
	return nil
}

// userLine is the first line of an exchange's user message, at most 160
// UTF-16 units ("" when the exchange is not loaded).
func (c *run) userLine(id string) string {
	for _, m := range c.ex[id].Messages {
		if m.Role == tree.RoleUser {
			line, _, _ := strings.Cut(m.Text, "\n")
			return jsstr.Slice(line, 0, 160)
		}
	}
	return ""
}

func (c *run) exchangeText(id string) string {
	var users, others []string
	for _, m := range c.ex[id].Messages {
		if m.Role == tree.RoleUser {
			users = append(users, m.Text)
		} else {
			others = append(others, m.Text)
		}
	}
	return jsstr.Slice(strings.Join(users, "\n")+"\n\n"+strings.Join(others, "\n"), 0, tree.QueryChars)
}

// embed is the client's embedTexts: each text is cut to 8000 UTF-16 units.
func (c *run) embed(ctx context.Context, texts []string) ([][]float64, error) {
	cut := make([]string, len(texts))
	for i, t := range texts {
		cut[i] = jsstr.Slice(t, 0, 8000)
	}
	return c.g.embed(ctx, cut)
}

func (c *run) exchangeVecs(ctx context.Context, ids []string) ([][]float64, error) {
	var missing []string
	for _, id := range tree.Unique(ids) {
		if _, ok := c.exVec[id]; !ok && jsstr.TrimSpace(c.exchangeText(id)) != "" {
			missing = append(missing, id)
		}
	}
	for i := 0; i < len(missing); i += 32 {
		batch := missing[i:min(i+32, len(missing))]
		texts := make([]string, len(batch))
		for j, id := range batch {
			texts[j] = c.exchangeText(id)
		}
		vs, err := c.embed(ctx, texts)
		if err != nil {
			return nil, err
		}
		for j, id := range batch {
			if j < len(vs) && vs[j] != nil {
				c.exVec[id] = vs[j]
			}
		}
	}
	out := make([][]float64, len(ids))
	for i, id := range ids {
		out[i] = c.exVec[id]
	}
	return out, nil
}

// refreshVecs embeds live nodes whose stored vector is missing or stale
// (text changed) and stores them.
func (c *run) refreshVecs(ctx context.Context) error {
	type embedItem struct{ NodeID, Text, SHA256 string }
	var stale []embedItem
	for _, n := range c.s.Live() {
		text := tree.EmbedText(n)
		sha := tree.SHA256Hex(text)
		if _, ok := c.vec[n.ID]; n.EmbeddedSHA256 == nil || *n.EmbeddedSHA256 != sha || !ok {
			stale = append(stale, embedItem{NodeID: n.ID, Text: text, SHA256: sha})
		}
	}
	for i := 0; i < len(stale); i += 32 {
		batch := stale[i:min(i+32, len(stale))]
		texts := make([]string, len(batch))
		for j, b := range batch {
			texts[j] = b.Text
		}
		vs, err := c.embed(ctx, texts)
		if err != nil {
			return err
		}
		items := make([]store.NodeVector, 0, len(batch))
		for j, b := range batch {
			if j < len(vs) && vs[j] != nil {
				c.vec[b.NodeID] = vs[j]
				items = append(items, store.NodeVector{NodeID: b.NodeID, SHA256: b.SHA256, Vector: vs[j]})
			}
		}
		// upstream: client.embed(...).catch(() => undefined); a vector that
		// is not stored is embedded again by the next refresh.
		_, _, _ = c.ws.SetEmbeddings(ctx, items)
		for _, b := range batch {
			if n := c.s.Node(b.NodeID); n != nil {
				n.EmbeddedSHA256 = new(b.SHA256)
			}
		}
	}
	return nil
}

// render is the model's view of a node. With detail it adds the summary texts
// and the first lines of the two most recent owners.
func (c *run) render(n tree.Node, detail bool) jsstr.Object {
	var parent any
	if n.ParentID != nil && *n.ParentID != "" {
		if p := c.s.Node(*n.ParentID); p != nil {
			parent = jsstr.Object{{Key: "id", Value: p.ID}, {Key: "title", Value: p.Title}}
		}
	}
	o := jsstr.Object{
		{Key: "id", Value: n.ID}, {Key: "kind", Value: n.Kind}, {Key: "title", Value: n.Title}, {Key: "aliases", Value: n.Aliases},
		{Key: "depth", Value: n.Depth}, {Key: "parent", Value: parent}, {Key: "owner_count", Value: len(c.s.Members(n))},
		{Key: "entities", Value: orEmpty(tail(n.Entities, 8))},
	}
	if detail {
		summary := make([]string, len(n.Summary))
		for i, f := range n.Summary {
			summary[i] = f.Text
		}
		lines := []string{}
		for _, id := range tail(n.Owners, 2) {
			lines = append(lines, jsstr.Slice(c.userLine(id), 0, 120))
		}
		o.Set("summary", summary)
		o.Set("recent_owner_lines", lines)
	}
	return o
}

func (c *run) renderWith(n tree.Node, summary any) jsstr.Object {
	o := c.render(n, false)
	o.Set("summary", summary)
	return o
}

type renderedEvidence struct {
	MessageID string `json:"message_id"`
	Quote     string `json:"quote"`
}

type renderedFact struct {
	Index    int                `json:"index"`
	Text     string             `json:"text"`
	Evidence []renderedEvidence `json:"evidence"`
}

func renderFacts(facts []tree.Fact) []renderedFact {
	out := make([]renderedFact, len(facts))
	for i, f := range facts {
		ev := make([]renderedEvidence, len(f.Evidence))
		for j, e := range f.Evidence {
			ev[j] = renderedEvidence{e.MessageID, e.Quote}
		}
		out[i] = renderedFact{i, f.Text, ev}
	}
	return out
}

func factTexts(facts []tree.Fact) []string {
	out := make([]string, len(facts))
	for i, f := range facts {
		out[i] = f.Text
	}
	return out
}

type pair [2]string

func pairsOf(facts []tree.Fact) []pair {
	var out []pair
	for _, f := range facts {
		for _, e := range f.Evidence {
			out = append(out, pair{e.MessageID, e.Quote})
		}
	}
	return out
}

func pairSet(lists ...[]pair) map[pair]bool {
	out := map[pair]bool{}
	for _, l := range lists {
		for _, p := range l {
			out[p] = true
		}
	}
	return out
}

// The texts are upstream's error messages ("unknown_message:<id>",
// "quote_not_in_supplied_text:<id>"), which reach the model in repair rounds;
// optional skips a step on either.
var (
	errUnknownMessage = errors.New("unknown_message")
	errQuoteNotInText = errors.New("quote_not_in_supplied_text")
)

// lift converts model evidence into stored evidence with its exchange id.
func (c *run) lift(f lFact) (tree.Fact, error) {
	out := tree.Fact{Text: jsstr.Slice(f.Text, 0, 500), Evidence: make([]tree.Evidence, 0, len(f.Evidence))}
	for _, e := range f.Evidence {
		t, ok := c.texts[e.MessageID]
		if !ok {
			return tree.Fact{}, fmt.Errorf("%w:%s", errUnknownMessage, e.MessageID)
		}
		out.Evidence = append(out.Evidence, tree.Evidence{UserMessageID: t.exchange, MessageID: e.MessageID, Quote: e.Quote})
	}
	return out, nil
}

func (c *run) liftAll(fs []lFact) ([]tree.Fact, error) {
	out := make([]tree.Fact, 0, len(fs))
	for _, f := range fs {
		x, err := c.lift(f)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, nil
}

// checker rejects a fact whose quote is neither in the supplied text of its
// message nor an inherited (message, quote) pair. It only reads c.texts, so
// concurrent decisions may share it.
func (c *run) checker(inherited map[pair]bool) func(lFact) error {
	return func(f lFact) error {
		for _, e := range f.Evidence {
			t, ok := c.texts[e.MessageID]
			if (!ok || !jsstr.Includes(t.text, e.Quote)) && !inherited[pair{e.MessageID, e.Quote}] {
				return fmt.Errorf("%w:%s", errQuoteNotInText, e.MessageID)
			}
		}
		return nil
	}
}

func checkAll(fs []lFact, ok func(lFact) error) error {
	for _, f := range fs {
		if err := ok(f); err != nil {
			return err
		}
	}
	return nil
}

// ask asks one decision and counts it.
func ask[T any](ctx context.Context, c *run, spec fncall.Spec[T]) (T, error) {
	c.llm++
	return decide(ctx, c, spec)
}

// decide asks one decision without counting it; it is safe to call from
// concurrent jobs (parallel counts them).
func decide[T any](ctx context.Context, c *run, spec fncall.Spec[T]) (T, error) {
	return fncall.Ask(ctx, c.g.model, spec)
}

// optional turns a validation failure of an optional step into a skip.
func (c *run) optional(ctx context.Context, name string, err error) error {
	if err == nil || ctx.Err() != nil {
		return err
	}
	if _, ok := errors.AsType[*fncall.ValidationExhaustedError](err); ok || errors.Is(err, errUnknownMessage) || errors.Is(err, errQuoteNotInText) {
		c.ops.add("fail_"+name, 1)
		return nil
	}
	return err
}

// commit applies ops locally (the same pure function as the store) and then
// in the store; a local invariant failure skips the step.
func (c *run) commit(ctx context.Context, name string, ops []tree.Op, expectIDs []string) (bool, error) {
	texts := make(map[string]string, len(c.texts))
	for id, t := range c.texts {
		texts[id] = t.text
	}
	applied, err := tree.ApplyOps(*c.s, ops, tree.ApplyContext{UserMessageID: c.user, Sequence: c.seq, Texts: texts})
	if err != nil {
		c.ops.add("fail_"+name, 1)
		return false, nil
	}
	expected := map[string]int{}
	for _, id := range tree.Unique(expectIDs) {
		if n := c.s.Node(id); n != nil {
			expected[id] = n.Revision
		}
	}
	if _, err := c.ws.ApplyOps(ctx, tree.ApplyRequest{UserMessageID: c.user, Ops: ops, Expected: expected}); err != nil {
		return false, err
	}
	*c.s = applied.State
	return true, nil
}

// ---------- steps ----------

type inserted struct {
	target   string
	created  bool
	entities []string
}

type candidate struct{ id, foundBy string }

const attachInstruction = `You maintain a persistent HIERARCHICAL topic tree of one user's conversations. Choose ONE owner node for the completed current exchange, or create a new node.
- action=attach: owner_id must be a candidate id; use it when the exchange continues or returns to that node's subject (same person's catch-up across days, same schedule unit, same investigation or product discussion belong together). Prefer the most specific candidate that fits.
- action=create: owner_id=null; title = short name the user would later use, written in the wording and language actually used in the conversation (keep English proper nouns, product and company names as written; never translate or rewrite into another language). parent_id = a candidate id or one of allowed_parent_ids ONLY if the new subject is a sub-aspect or branch of that parent topic; otherwise null. kind=rule ONLY for a standing instruction from the user about how the assistant must behave from now on (preferences, procedures, defaults such as "always book rooms near the 17th floor"); facts, legal/regulatory criteria, research findings and conclusions are NEVER rules, even when they read like criteria — they are topics. Rules stay separate from events; a single scheduled/one-off action is kind=event; otherwise topic.
- aliases: other surface forms that literally appear in the exchange (never invented). entities: up to 8 people, organizations, products or dates literally named (original spelling). mentions: other candidate ids merely referenced.
Return rationale briefly, no chain-of-thought.`

type messageView struct {
	MessageID string `json:"message_id"`
	Role      string `json:"role"`
	Text      string `json:"text"`
}

type recentView struct {
	ExchangeID string `json:"exchange_id"`
	UserLine   string `json:"user_line"`
}

type attachData struct {
	CurrentExchange  []messageView  `json:"current_exchange"`
	Recent           []recentView   `json:"recent"`
	NewNodeID        string         `json:"new_node_id"`
	AllowedParentIDs []string       `json:"allowed_parent_ids"`
	Candidates       []jsstr.Object `json:"candidates"`
}

func isHangul(r rune) bool { return r >= '가' && r <= '힣' }

// hangulRatio is the share of Hangul syllables among the letters of t.
func hangulRatio(t string) float64 {
	letters, hangul := 0, 0
	for p := range jsstr.Points(t) {
		r := []rune(p)[0]
		if len([]rune(p)) == 1 && unicode.IsLetter(r) {
			letters++
			if isHangul(r) {
				hangul++
			}
		}
	}
	if letters == 0 {
		return 0
	}
	return float64(hangul) / float64(letters)
}

func (c *run) insert(ctx context.Context) (inserted, error) {
	s := c.s
	ex := c.ex[c.user]
	text := c.exchangeText(c.user)
	qvs, err := c.exchangeVecs(ctx, []string{c.user})
	if err != nil {
		return inserted{}, err
	}
	if err := c.refreshVecs(ctx); err != nil {
		return inserted{}, err
	}
	var cands []candidate
	set := func(id, how string) {
		for i := range cands {
			if cands[i].id == id {
				cands[i].foundBy += "+" + how
				return
			}
		}
		cands = append(cands, candidate{id, how})
	}
	if qv := qvs[0]; qv != nil {
		top := 4
		candidates := s.CandidateNodes()
		var picked []tree.DescentScore
		for _, d := range tree.Descend(*s, qv, c.vecOf, tree.DescentOptions{Top: &top}) {
			if slices.ContainsFunc(candidates, func(n tree.Node) bool { return n.ID == d.ID }) {
				picked = append(picked, d)
			}
		}
		for _, d := range head(picked, 3) {
			// Descent comes first, so each id is new here.
			set(d.ID, "descent")
		}
	}
	var hits []tree.SearchHit
	for _, r := range tree.KeywordRank(*s, text) {
		if r.Score > 0 {
			hits = append(hits, r)
		}
	}
	for _, r := range head(hits, 3) {
		set(r.ID, "bm25")
	}
	var prevNode *tree.Node
	if len(s.Processed) > 0 {
		prevNode = s.OwnerNode(s.Processed[len(s.Processed)-1])
	}
	if prevNode != nil && prevNode.Status != tree.NodeMerged {
		set(prevNode.ID, "previous")
	}
	candidateIDs := make([]string, len(cands))
	for i, x := range cands {
		candidateIDs[i] = x.id
	}
	var withAncestors []string
	for _, id := range candidateIDs {
		withAncestors = append(withAncestors, id)
		for _, a := range s.Ancestors(id) {
			withAncestors = append(withAncestors, a.ID)
		}
	}
	parentOK := []string{}
	for _, id := range tree.Unique(withAncestors) {
		if n := s.Node(id); n == nil || n.Kind != tree.NodeRule {
			parentOK = append(parentOK, id)
		}
	}
	newID := c.newID()
	userText := c.userText()
	korean := hangulRatio(userText) > 0.3

	current := make([]messageView, len(ex.Messages))
	for i, m := range ex.Messages {
		current[i] = messageView{m.MessageID, m.Role, jsstr.Slice(m.Text, 0, 3000)}
	}
	recent := []recentView{}
	for _, id := range tail(s.Processed, 3) {
		recent = append(recent, recentView{id, c.userLine(id)})
	}
	views := make([]jsstr.Object, len(cands))
	for i, x := range cands {
		v := c.render(*s.Node(x.id), true)
		v.Set("found_by", x.foundBy)
		views[i] = v
	}
	a, err := ask(ctx, c, fncall.Spec[attachAnswer]{
		Name: "tree_attach", Schema: attachSchema, Instruction: attachInstruction,
		Data: attachData{current, recent, newID, parentOK, views},
		Check: func(v attachAnswer) error {
			if v.Action == "attach" {
				if v.OwnerID == nil || *v.OwnerID == "" || !slices.Contains(candidateIDs, *v.OwnerID) {
					return errors.New("attach_needs_candidate_owner_id")
				}
			} else {
				if v.OwnerID != nil || jsstr.TrimSpace(v.Title) == "" {
					return errors.New("create_needs_null_owner_and_title")
				}
				if v.ParentID != nil && !slices.Contains(parentOK, *v.ParentID) {
					return errors.New("parent_not_allowed")
				}
				if korean && !strings.ContainsFunc(v.Title, isHangul) && !jsstr.Includes(jsstr.Lower(userText), jsstr.Lower(v.Title)) {
					return errors.New("title_must_follow_conversation_wording_korean")
				}
			}
			if slices.ContainsFunc(v.Mentions, func(x string) bool { return !slices.Contains(candidateIDs, x) }) {
				return errors.New("unknown_mention")
			}
			return nil
		},
	})
	var answer *attachAnswer
	if err == nil {
		answer = &a
	} else if _, ok := errors.AsType[*fncall.ValidationExhaustedError](err); ok {
		c.ops.add("fallback_create", 1)
	} else {
		return inserted{}, err
	}
	haystack := jsstr.Lower(userText + "\n" + text)
	aliases := []string{}
	var mentions, entities []string
	var parentID *string
	if answer != nil {
		for _, x := range answer.Aliases {
			if jsstr.Includes(haystack, jsstr.Lower(x)) {
				aliases = append(aliases, x)
			}
		}
		mentions, entities, parentID = answer.Mentions, answer.Entities, answer.ParentID
	}
	if entities == nil {
		entities = []string{}
	}
	var ops []tree.Op
	var target string
	created := false
	if answer == nil || answer.Action == "create" {
		target, created = newID, true
		kind, title := string(tree.NodeTopic), ""
		if answer != nil {
			kind, title = answer.Kind, jsstr.TrimSpace(answer.Title)
		}
		if title == "" {
			title = jsstr.Slice(jsstr.TrimSpace(userText), 0, 40)
		}
		if title == "" {
			title = "대화"
		}
		ops = append(ops, tree.Op{Op: tree.OpCreateNode, ID: newID, Kind: kind, Title: jsstr.Slice(title, 0, 300), Aliases: aliases, Entities: entities, ParentID: parentID})
		c.ops.add("create", 1)
		if parentID != nil && *parentID != "" {
			c.ops.add("create_child", 1)
		}
	} else {
		target = *answer.OwnerID
		c.ops.add("attach", 1)
		if len(aliases) > 0 {
			ops = append(ops, tree.Op{Op: tree.OpPatchSummary, NodeID: target, Remove: []int{}, Facts: []tree.Fact{}, Aliases: aliases})
		}
	}
	others := []string{}
	for _, m := range mentions {
		if m != target {
			others = append(others, m)
		}
	}
	ops = append(ops, tree.Op{Op: tree.OpAttach, NodeID: target, UserMessageID: c.user, Mentions: others, Entities: entities})
	var expect []string
	if !created {
		expect = append(expect, target)
	}
	expect = append(expect, mentions...)
	if parentID != nil && *parentID != "" {
		expect = append(expect, *parentID)
	}
	ok, err := c.commit(ctx, "attach", ops, expect)
	if err != nil {
		return inserted{}, err
	}
	if !ok {
		return inserted{}, errors.New("attach_rejected")
	}
	return inserted{target, created, entities}, nil
}

const patchInstruction = `Update this node's summary incrementally after the current exchange. Return a PATCH: remove_fact_indexes = zero-based indexes into the supplied summary of facts that are superseded, corrected (including advice edits) or redundant; facts = at most 3 NEW concise facts (<=200 chars each, in the language used in the conversation) with 1-2 evidence entries {message_id, quote}; quote must be an exact substring of the supplied text of that message_id. Keep the summary at about 12 facts or fewer by consolidating (hard cap 20). Corrected facts MUST be removed before adding the latest version. add_aliases: surface forms that literally occur in the text. Do not invent. Brief rationale.`

const ancestorInstruction = `Rewrite the summary of this ANCESTOR node concisely (3-8 facts, <=200 chars each, in the conversation's language) so that it gives an overview of the whole branch beneath it, reflecting the current exchange and the children summaries. Newest corrected facts win; drop superseded ones. Each fact needs 1-2 evidence entries {message_id, quote} where quote is an exact substring of a supplied current-exchange text OR copied exactly from a supplied children/ancestor evidence entry. Do not invent.`

type exchangeMessage struct {
	MessageID string `json:"message_id"`
	Text      string `json:"text"`
}

type patchData struct {
	Node             jsstr.Object      `json:"node"`
	CurrentExchange  []exchangeMessage `json:"current_exchange"`
	EarlierExchanges []messageView     `json:"earlier_exchanges"`
}

type childView struct {
	ID      string         `json:"id"`
	Title   string         `json:"title"`
	Summary []renderedFact `json:"summary"`
}

type ancestorData struct {
	Ancestor        jsstr.Object      `json:"ancestor"`
	Children        []childView       `json:"children"`
	CurrentExchange []exchangeMessage `json:"current_exchange"`
	Touched         string            `json:"touched_child_or_descendant"`
}

func (c *run) summaries(ctx context.Context, target string) error {
	s := c.s
	n := *s.Node(target)
	anc := head(s.Ancestors(target), tree.MaxAncestors)
	ex := []exchangeMessage{}
	for _, m := range c.ex[c.user].Messages {
		ex = append(ex, exchangeMessage{m.MessageID, jsstr.Slice(m.Text, 0, 3000)})
	}
	var others []string
	for _, o := range n.Owners {
		if o != c.user {
			others = append(others, o)
		}
	}
	priorIDs := tail(others, 3)
	if err := c.loadSources(ctx, priorIDs); err != nil {
		return err
	}
	prior := []messageView{}
	for _, o := range priorIDs {
		for _, m := range c.ex[o].Messages {
			prior = append(prior, messageView{m.MessageID, m.Role, jsstr.Slice(m.Text, 0, 1200)})
		}
	}
	patchInherited := pairSet(pairsOf(n.Summary))
	patchJob := func() (patchAnswer, error) {
		return decide(ctx, c, fncall.Spec[patchAnswer]{
			Name: "tree_summary_patch", Schema: patchSchema, Instruction: patchInstruction,
			Data: patchData{c.renderWith(n, renderFacts(n.Summary)), ex, prior},
			Check: func(v patchAnswer) error {
				if err := checkAll(v.Facts, c.checker(patchInherited)); err != nil {
					return err
				}
				if len(tree.Unique(v.RemoveFactIndexes)) != len(v.RemoveFactIndexes) || slices.ContainsFunc(v.RemoveFactIndexes, func(i int) bool { return i >= len(n.Summary) }) {
					return errors.New("invalid_fact_index")
				}
				if len(n.Summary)-len(v.RemoveFactIndexes)+len(v.Facts) > 20 {
					return errors.New("summary_over_20_facts: remove or consolidate more")
				}
				return nil
			},
		})
	}
	ancJobs := make([]func() (rewriteAnswer, error), 0, len(anc))
	for _, a := range anc {
		kids := s.Children(a.ID)
		lists := [][]pair{pairsOf(a.Summary)}
		views := make([]childView, len(kids))
		for i, k := range kids {
			lists = append(lists, pairsOf(k.Summary))
			views[i] = childView{k.ID, k.Title, renderFacts(tail(k.Summary, 6))}
		}
		inherited := pairSet(lists...)
		data := ancestorData{c.renderWith(a, renderFacts(a.Summary)), views, ex, target}
		ancJobs = append(ancJobs, func() (rewriteAnswer, error) {
			return decide(ctx, c, fncall.Spec[rewriteAnswer]{
				Name: "tree_ancestor_summary", Schema: rewriteSchema, Instruction: ancestorInstruction, Data: data,
				Check: func(v rewriteAnswer) error { return checkAll(v.Facts, c.checker(inherited)) },
			})
		})
	}
	// Inherited evidence from existing facts is quotable too: register its
	// texts. Upstream does this right after starting the decisions, before
	// any answer is checked, so it is done before they start here.
	c.inherit(n.Summary)
	for _, a := range anc {
		c.inherit(a.Summary)
		for _, k := range s.Children(a.ID) {
			c.inherit(k.Summary)
		}
	}
	// The patch and the ancestor rewrites are one Promise.all upstream.
	c.llm += 1 + len(ancJobs)
	waitPatch, waitRewrites := start([]func() (patchAnswer, error){patchJob}), start(ancJobs)
	patches, patchErrs := waitPatch()
	rewrites, rewriteErrs := waitRewrites()
	patch, patchErr := patches[0], patchErrs[0]
	firstErr := c.optional(ctx, "patch", patchErr)
	for _, err := range rewriteErrs {
		if err := c.optional(ctx, "ancestor", err); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		return firstErr
	}
	if patchErr == nil {
		p := patch
		facts, err := c.liftAll(p.Facts)
		if err != nil {
			return err
		}
		userText := ""
		for _, m := range c.ex[c.user].Messages {
			if m.Role == tree.RoleUser {
				userText = m.Text
				break
			}
		}
		userText = jsstr.Lower(userText)
		aliases := []string{}
		for _, a := range p.AddAliases {
			if jsstr.Includes(userText, jsstr.Lower(a)) {
				aliases = append(aliases, a)
			}
		}
		ok, err := c.commit(ctx, "patch", []tree.Op{{Op: tree.OpPatchSummary, NodeID: target, Remove: p.RemoveFactIndexes, Facts: facts, Aliases: aliases}}, []string{target})
		if err != nil {
			return err
		}
		if ok {
			c.ops.add("summary_patch", 1)
		}
	}
	for i, a := range anc {
		if rewriteErrs[i] != nil {
			continue
		}
		r := rewrites[i]
		facts, err := c.liftAll(r.Facts)
		if err != nil {
			return err
		}
		ok, err := c.commit(ctx, "ancestor", []tree.Op{{Op: tree.OpSetSummary, NodeID: a.ID, Facts: facts}}, []string{a.ID})
		if err != nil {
			return err
		}
		if ok {
			c.ops.add("ancestor_rewrite", 1)
		}
	}
	return nil
}

// parallel runs one model decision per job concurrently, as upstream's
// Promise.all, counts them and waits for all of them. Jobs use decide and
// must not change c; they may read c.texts.
func parallel[T any](c *run, jobs []func() (T, error)) ([]T, []error) {
	c.llm += len(jobs)
	return start(jobs)()
}

// start starts one goroutine per job and returns a function that waits for
// them and returns their results in job order. It does not count the
// decisions; parallel does.
func start[T any](jobs []func() (T, error)) func() ([]T, []error) {
	vals, errs := make([]T, len(jobs)), make([]error, len(jobs))
	var wg sync.WaitGroup
	for i, job := range jobs {
		wg.Go(func() { vals[i], errs[i] = job() })
	}
	return func() ([]T, []error) {
		wg.Wait()
		return vals, errs
	}
}

const sameInstruction = "Do these two nodes cover the SAME topic, such that a user would naturally expect their exchanges in one place (e.g. the same person's catch-up on different days, the same schedule unit, the same investigation)? Different aspects of a broader theme, or merely related topics, are NOT the same. Answer yes/no with a brief rationale."

const mergeInstruction = "Two nodes about the same topic are being merged. Return the merged title (reuse one of the two titles or the wording the user used; do not translate), up to 6 aliases (existing titles/aliases only) and a consolidated summary of at most 12 facts. Corrected/superseded facts are dropped. Each fact keeps 1-2 evidence entries copied EXACTLY from the supplied evidence (message_id + quote). Do not invent."

type sameData struct {
	A      jsstr.Object `json:"a"`
	B      jsstr.Object `json:"b"`
	Cosine float64      `json:"cosine"`
	Shared []string     `json:"shared_entities"`
}

type mergeData struct {
	Keep   jsstr.Object `json:"keep"`
	Absorb jsstr.Object `json:"absorb"`
}

// fixed3 is +x.toFixed(3).
func fixed3(x float64) float64 {
	v, err := strconv.ParseFloat(jsstr.ToFixed(x, 3), 64)
	if err != nil {
		return x // NaN or Infinity text; JSON writes null either way
	}
	return v
}

func (c *run) confirmMerges(ctx context.Context, pairs []tree.PairScore, limit int) error {
	s := c.s
	var todo []tree.PairScore
	for _, p := range pairs {
		if !tree.AskedRecently(*s, c.memo, "merge", p.A, p.B) {
			todo = append(todo, p)
		}
	}
	todo = head(todo, limit)
	jobs := make([]func() (sameAnswer, error), len(todo))
	for i, p := range todo {
		data := sameData{c.render(*s.Node(p.A), true), c.render(*s.Node(p.B), true), fixed3(p.Cos), p.Shared}
		jobs[i] = func() (sameAnswer, error) {
			return decide(ctx, c, fncall.Spec[sameAnswer]{Name: "tree_same_topic", Schema: sameSchema, Data: data, Instruction: sameInstruction})
		}
	}
	answers, errs := parallel(c, jobs)
	for _, err := range errs {
		if err := c.optional(ctx, "same_topic", err); err != nil {
			return err
		}
	}
	dead := map[string]bool{}
	for i, p := range todo {
		c.ops.add("merge_asked", 1)
		if errs[i] != nil {
			continue
		}
		ans := answers[i]
		if !ans.SameTopic {
			tree.Remember(*s, c.memo, "merge", p.A, p.B)
			continue
		}
		if dead[p.A] || dead[p.B] {
			continue
		}
		a, b := s.Node(p.A), s.Node(p.B)
		if a == nil || b == nil || a.Status == tree.NodeMerged || b.Status == tree.NodeMerged {
			continue
		}
		size := func(n tree.Node) int { return len(s.Members(n)) }
		from, into := *a, *b
		if size(*a) > size(*b) || (size(*a) == size(*b) && a.CreatedSequence < b.CreatedSequence) {
			from, into = *b, *a
		}
		c.inherit(slices.Concat(from.Summary, into.Summary))
		inherited := pairSet(pairsOf(from.Summary), pairsOf(into.Summary))
		ms, err := ask(ctx, c, fncall.Spec[mergeSummaryAnswer]{
			Name: "tree_merge_summary", Schema: mergeSummarySchema, Instruction: mergeInstruction,
			Data:  mergeData{c.renderWith(into, renderFacts(into.Summary)), c.renderWith(from, renderFacts(from.Summary))},
			Check: func(v mergeSummaryAnswer) error { return checkAll(v.Facts, c.checker(inherited)) },
		})
		if err := c.optional(ctx, "merge_summary", err); err != nil {
			return err
		}
		op := tree.Op{Op: tree.OpMerge, From: from.ID, Into: into.ID}
		if err == nil {
			if op.Summary, err = c.liftAll(ms.Facts); err != nil {
				return err
			}
		}
		ok, err := c.commit(ctx, "merge", []tree.Op{op}, []string{from.ID, into.ID})
		if err != nil {
			return err
		}
		if ok {
			c.ops.add("merge", 1)
			dead[from.ID] = true
		}
	}
	return nil
}

const splitInstruction = "This node has grown large. The clusters were found by embedding similarity of its exchanges. Decide whether they are clearly distinct sub-topics a user would call by different names. If yes: split=true and give EVERY cluster exactly one part {cluster, title (conversation wording, no translation), kind (rule ONLY for standing user instructions about assistant behaviour; facts and legal criteria are topics), aliases (literally occurring), facts (0-3 new facts with exact quotes from the supplied cluster text)}. If the clusters are really one topic: split=false and parts=[]."

type shownExchange struct {
	UserMessageID      string `json:"user_message_id"`
	User               string `json:"user"`
	AssistantMessageID string `json:"assistant_message_id"`
	Assistant          string `json:"assistant"`
}

type shownCluster struct {
	Cluster   int             `json:"cluster"`
	Exchanges []shownExchange `json:"exchanges"`
}

type splitData struct {
	Node       jsstr.Object   `json:"node"`
	Silhouette float64        `json:"silhouette"`
	Clusters   []shownCluster `json:"clusters"`
}

func (c *run) maybeSplit(ctx context.Context, nodeID string) error {
	s := c.s
	np := s.Node(nodeID)
	if np == nil || np.Status == tree.NodeMerged || len(np.Owners) < tree.SplitMinOwners {
		return nil
	}
	n := *np
	key := "split:" + n.ID
	if memo, ok := c.memo[key]; ok && len(n.Owners) < memo+6 {
		return nil
	}
	var real []string
	for _, o := range n.Owners {
		if !slices.Contains(s.Noise, o) {
			real = append(real, o)
		}
	}
	if err := c.loadSources(ctx, real); err != nil {
		return err
	}
	vecs, err := c.exchangeVecs(ctx, real)
	if err != nil {
		return err
	}
	var usableIDs []string
	var usable [][]float64
	for i, id := range real {
		if vecs[i] != nil {
			usableIDs, usable = append(usableIDs, id), append(usable, vecs[i])
		}
	}
	c.memo[key] = len(n.Owners)
	minSize, minSil := 3, 0.12
	proposal := tree.ProposeSplit(usable, tree.SplitOptions{MinSize: &minSize, MinSilhouette: &minSil})
	if proposal == nil {
		return nil
	}
	c.ops.add("split_proposed", 1)
	clusterOwners := make([][]string, len(proposal.Clusters))
	shown := make([]shownCluster, len(proposal.Clusters))
	for k, cl := range proposal.Clusters {
		owners := []string{}
		for _, i := range cl {
			if i >= 0 && i < len(usableIDs) {
				owners = append(owners, usableIDs[i])
			}
		}
		clusterOwners[k] = owners
		exchanges := []shownExchange{}
		for _, o := range owners {
			var se shownExchange
			ms := c.ex[o].Messages
			if i := slices.IndexFunc(ms, func(m tree.SourceMessage) bool { return m.Role == tree.RoleUser }); i >= 0 {
				se.UserMessageID, se.User = ms[i].MessageID, jsstr.Slice(ms[i].Text, 0, 220)
			}
			if i := slices.IndexFunc(ms, func(m tree.SourceMessage) bool { return m.Role == tree.RoleAssistant }); i >= 0 {
				se.AssistantMessageID, se.Assistant = ms[i].MessageID, jsstr.Slice(ms[i].Text, 0, 220)
			}
			exchanges = append(exchanges, se)
		}
		shown[k] = shownCluster{k, exchanges}
	}
	res, err := ask(ctx, c, fncall.Spec[splitAnswer]{
		Name: "tree_split_confirm", Schema: splitConfirmSchema, Instruction: splitInstruction,
		Data: splitData{c.renderWith(n, factTexts(n.Summary)), fixed3(proposal.Silhouette), shown},
		Check: func(v splitAnswer) error {
			if !v.Split {
				return nil
			}
			clusters := make([]int, len(v.Parts))
			for i, p := range v.Parts {
				clusters[i] = p.Cluster
			}
			if len(v.Parts) != len(clusterOwners) || len(tree.Unique(clusters)) != len(clusterOwners) ||
				slices.ContainsFunc(v.Parts, func(p splitPartAnswer) bool { return p.Cluster >= len(clusterOwners) || jsstr.TrimSpace(p.Title) == "" }) {
				return errors.New("every_cluster_needs_one_part")
			}
			ok := c.checker(map[pair]bool{})
			for _, p := range v.Parts {
				if err := checkAll(p.Facts, ok); err != nil {
					return err
				}
			}
			return nil
		},
	})
	// A skipped decision leaves res zero, so Split is false.
	if err := c.optional(ctx, "split", err); err != nil || !res.Split {
		return err
	}
	assigned := map[string]int{}
	for k, os := range clusterOwners {
		for _, o := range os {
			assigned[o] = k
		}
	}
	last := 0
	for _, o := range n.Owners {
		if k, ok := assigned[o]; ok {
			last = k
		} else {
			assigned[o] = last
		}
	}
	factsOf := func(k int) []tree.Fact {
		var out []tree.Fact
		for _, f := range n.Summary {
			if a, ok := assigned[f.Evidence[0].UserMessageID]; ok && a == k {
				out = append(out, f)
			}
		}
		return out
	}
	sorted := slices.Clone(res.Parts)
	slices.SortStableFunc(sorted, func(a, b splitPartAnswer) int { return a.Cluster - b.Cluster })
	parts := make([]tree.SplitPart, 0, len(sorted))
	for _, p := range sorted {
		owners := []string{}
		for _, o := range n.Owners {
			if a, ok := assigned[o]; ok && a == p.Cluster {
				owners = append(owners, o)
			}
		}
		id := c.newID() // upstream draws the id before lifting the facts
		lifted, err := c.liftAll(p.Facts)
		if err != nil {
			return err
		}
		parts = append(parts, tree.SplitPart{
			ID: id, Title: jsstr.Slice(jsstr.TrimSpace(p.Title), 0, 300), Kind: tree.NodeKind(p.Kind), Aliases: p.Aliases,
			Owners: owners, Facts: tail(slices.Concat(tail(factsOf(p.Cluster), 8), lifted), 12),
		})
	}
	if slices.ContainsFunc(parts, func(p tree.SplitPart) bool { return len(p.Owners) == 0 }) {
		return nil
	}
	ok, err := c.commit(ctx, "split", []tree.Op{{Op: tree.OpSplit, NodeID: n.ID, Parts: parts}}, []string{n.ID})
	if err != nil {
		return err
	}
	if ok {
		c.ops.add("split", 1)
		c.ops.add("split_children", len(parts))
	}
	return nil
}

const parentInstruction = "Do these sibling topic nodes share ONE broader parent theme that a user would recognise as a larger branch (e.g. a product/company and its sub-aspects)? If yes: share_parent=true, a parent title in the wording the user used (no translation; English proper nouns kept), up to 6 aliases that literally appear in the node titles/aliases, and 2-5 overview facts with evidence copied EXACTLY (message_id + quote) from the supplied evidence. If they are merely loosely related, share_parent=false with empty title, aliases, facts."

type parentData struct {
	Nodes []jsstr.Object `json:"nodes"`
}

func parentKey(cl []string) string {
	sorted := slices.Clone(cl)
	slices.SortStableFunc(sorted, jsstr.CompareUTF16)
	return "parent:" + strings.Join(sorted, "|")
}

func (c *run) periodic(ctx context.Context) error {
	s := c.s
	if err := c.refreshVecs(ctx); err != nil {
		return err
	}
	pairs := tree.SweepPairs(*s, c.vecOf)
	c.ops.add("sweep_pairs", len(pairs))
	if err := c.confirmMerges(ctx, pairs, 10); err != nil {
		return err
	}
	if err := c.refreshVecs(ctx); err != nil {
		return err
	}
	var clusters [][]string
	for _, cl := range tree.ParentClusters(*s, c.vecOf) {
		if _, ok := c.memo[parentKey(cl)]; !ok {
			clusters = append(clusters, cl)
		}
	}
	clusters = head(clusters, 5)
	jobs := make([]func() (parentAnswer, error), len(clusters))
	for i, cl := range clusters {
		ns := make([]tree.Node, len(cl))
		var lists [][]pair
		for j, id := range cl {
			ns[j] = *s.Node(id)
			lists = append(lists, pairsOf(ns[j].Summary))
		}
		inherited := pairSet(lists...)
		for _, n := range ns {
			c.inherit(n.Summary)
		}
		views := make([]jsstr.Object, len(ns))
		for j, n := range ns {
			views[j] = c.renderWith(n, renderFacts(tail(n.Summary, 6)))
		}
		jobs[i] = func() (parentAnswer, error) {
			return decide(ctx, c, fncall.Spec[parentAnswer]{
				Name: "tree_parent_theme", Schema: parentConfirmSchema, Instruction: parentInstruction, Data: parentData{views},
				Check: func(v parentAnswer) error {
					if !v.ShareParent {
						return nil
					}
					if jsstr.TrimSpace(v.Title) == "" || len(v.Facts) < 1 {
						return errors.New("parent_needs_title_and_facts")
					}
					return checkAll(v.Facts, c.checker(inherited))
				},
			})
		}
	}
	answers, errs := parallel(c, jobs)
	for _, err := range errs {
		if err := c.optional(ctx, "parent", err); err != nil {
			return err
		}
	}
	for i, cl := range clusters {
		c.memo[parentKey(cl)] = 1
		if errs[i] != nil {
			continue
		}
		a := answers[i]
		if !a.ShareParent {
			continue
		}
		id := c.newID() // upstream draws the id before lifting the facts
		facts, err := c.liftAll(a.Facts)
		if err != nil {
			return err
		}
		op := tree.Op{Op: tree.OpCreateParent, ID: id, MemberIDs: cl, Title: jsstr.Slice(jsstr.TrimSpace(a.Title), 0, 300), Kind: string(tree.NodeTopic), Aliases: a.Aliases, Facts: facts}
		ok, err := c.commit(ctx, "parent", []tree.Op{op}, cl)
		if err != nil {
			return err
		}
		if ok {
			c.ops.add("parent", 1)
		}
	}
	return nil
}

const linkInstruction = "Confirm which candidate links are real and useful. reference = the two nodes (in different branches) genuinely refer to the same entity or concern so that a user asking about one would want the other. governs = the \"from\" rule node actually applies to the \"to\" node's subject. Reject coincidental entity overlap. Return one decision per candidate index."

type linkCandidateView struct {
	Index    int           `json:"index"`
	LinkKind tree.LinkKind `json:"link_kind"`
	From     jsstr.Object  `json:"from"`
	To       jsstr.Object  `json:"to"`
	Shared   []string      `json:"shared_entities"`
}

type linkData struct {
	Current    jsstr.Object        `json:"current"`
	Candidates []linkCandidateView `json:"candidates"`
}

func (c *run) links(ctx context.Context, target string, created bool, entities []string) error {
	s := c.s
	cand := tree.CrossLinkCandidates(*s, target, entities, created, c.vecOf)
	if len(cand) == 0 {
		return nil
	}
	c.ops.add("link_candidates", len(cand))
	views := make([]linkCandidateView, len(cand))
	for i, p := range cand {
		views[i] = linkCandidateView{i, p.KindOptions[0], c.render(*s.Node(p.From), false), c.render(*s.Node(p.To), true), p.Shared}
	}
	res, err := ask(ctx, c, fncall.Spec[linkAnswer]{
		Name: "tree_link_confirm", Schema: linkConfirmSchema, Instruction: linkInstruction,
		Data: linkData{c.render(*s.Node(target), false), views},
		Check: func(v linkAnswer) error {
			if slices.ContainsFunc(v.Decisions, func(d linkDecision) bool { return d.Index >= len(cand) }) {
				return errors.New("bad_index")
			}
			return nil
		},
	})
	if err != nil {
		return c.optional(ctx, "links", err)
	}
	var userMsg *tree.SourceMessage
	ms := c.ex[c.user].Messages
	if i := slices.IndexFunc(ms, func(m tree.SourceMessage) bool { return m.Role == tree.RoleUser }); i >= 0 {
		userMsg = &ms[i]
	}
	for _, d := range res.Decisions {
		if !d.Link || d.Index >= len(cand) {
			continue
		}
		p := cand[d.Index]
		kind := tree.LinkReference
		if len(p.KindOptions) > 0 {
			kind = p.KindOptions[0]
		}
		from, to := s.Node(p.From), s.Node(p.To)
		if from == nil || to == nil || from.Status == tree.NodeMerged || to.Status == tree.NodeMerged || from.ID == to.ID {
			continue
		}
		var ev []tree.Evidence
		switch {
		case kind == tree.LinkGoverns && len(from.Summary) > 0:
			ev = head(slices.Clone(from.Summary[0].Evidence), 1)
		case userMsg != nil:
			ev = []tree.Evidence{{UserMessageID: c.user, MessageID: userMsg.MessageID, Quote: jsstr.Slice(jsstr.TrimSpace(userMsg.Text), 0, 200)}}
		}
		if len(ev) == 0 || ev[0].Quote == "" {
			continue
		}
		fromID, toID := from.ID, to.ID
		ok, err := c.commit(ctx, "link", []tree.Op{{Op: tree.OpAddLink, From: fromID, To: toID, Kind: string(kind), Evidence: ev, Confidence: 0.8}}, nil)
		if err != nil {
			return err
		}
		if ok {
			c.ops.add("link_"+string(kind), 1)
		}
	}
	return nil
}
