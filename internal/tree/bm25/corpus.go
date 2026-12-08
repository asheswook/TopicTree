package bm25

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"time"

	"knowledgetree/internal/jsstr"
)

type Source struct {
	MessageID  string `json:"message_id"`
	ExchangeID string `json:"exchange_id"`
	Sequence   int    `json:"sequence"`
	Content    string `json:"content"`
	SHA256     string `json:"sha256"`
	Kind       string `json:"kind"`
	CreatedAt  string `json:"created_at"`
}

type Exchange struct {
	ID       string `json:"id"`
	Sequence int    `json:"sequence"`
}

type Corpus struct {
	WorkspaceID    string     `json:"workspace_id"`
	ConversationID string     `json:"conversation_id"`
	Version        string     `json:"version"`
	Child          Exchange   `json:"child"`
	Current        Source     `json:"current"`
	Sources        []Source   `json:"sources"`
	Exchanges      []Exchange `json:"exchanges"`
}

const spaceClass = `[\t\n\v\f\r \x{00a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}\x{feff}]`

var (
	koreanIntent  = regexp.MustCompile(`(?s)(?:확인|찾|살펴|계산|진행|정리|알려|보내|조사|예약|등록|취소|보고|비교|추가|수정|변경|확보|되돌려|시도|접속|검색|만들|말씀드).*(?:할게요|하겠습니다|볼게요|드릴게요|겠습니다|둘게요)[.!。]?$`)
	ack           = regexp.MustCompile(`^(?:네[.!]?|알겠습니다[.!]?|좋아요[.!]?|👍[^\n\r\x{2028}\x{2029}]*)$`)
	englishIntent = regexp.MustCompile(`(?i)^(?:I(?:'ll| will)|Let me)` + spaceClass +
		`[^\n]*(?:check|look|search|investigate|review|work on)[^\n]*[.!]?$`)
)

func Substantive(source Source) bool {
	text := jsstr.TrimSpace(source.Content)
	if source.Kind == "progress" || text == "" {
		return false
	}
	if source.Kind == "user" || jsstr.Len(text) >= 350 {
		return true
	}
	return !(koreanIntent.MatchString(text) || ack.MatchString(text) || englishIntent.MatchString(text))
}

func PriorSources(corpus Corpus) []Source {
	out := []Source{}
	cutoff, ok := timestamp(corpus.Current.CreatedAt)
	if !ok {
		return out
	}
	for _, s := range corpus.Sources {
		if s.Sequence >= corpus.Child.Sequence {
			continue
		}
		if t, ok := timestamp(s.CreatedAt); ok && t <= cutoff && Substantive(s) {
			out = append(out, s)
		}
	}
	return out
}

func timestamp(s string) (int64, bool) {
	// Corpus timestamps are ISO dates. Date.parse compares only millisecond precision.
	for _, layout := range [...]string{
		time.RFC3339Nano, "2006-01-02T15:04:05Z0700", "2006-01-02T15:04Z07:00",
		"2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02 15:04:05Z07:00",
		"2006-01-02 15:04:05", time.DateOnly, "2006-01", "2006",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UnixMilli(), true
		}
	}
	return 0, false
}

// CorpusCache keeps exactly one index, keyed by the snapshot and child sequence.
type CorpusCache struct {
	key   cacheKey
	index *Index
}

type cacheKey struct {
	workspace, conversation, version string
	sequence                         int
}

func (c *CorpusCache) Index(corpus Corpus) *Index {
	key := cacheKey{corpus.WorkspaceID, corpus.ConversationID, corpus.Version, corpus.Child.Sequence}
	if c.index != nil && c.key == key {
		return c.index
	}
	sources := PriorSources(corpus)
	exchanges := make([]Exchange, 0, len(corpus.Exchanges))
	for _, e := range corpus.Exchanges {
		if e.Sequence < corpus.Child.Sequence {
			exchanges = append(exchanges, e)
		}
	}
	slices.SortStableFunc(exchanges, func(a, b Exchange) int { return cmp.Compare(a.Sequence, b.Sequence) })
	docs := make([]Doc, 0, len(exchanges))
	for _, e := range exchanges {
		contents := []string{}
		for _, s := range sources {
			if s.ExchangeID == e.ID {
				contents = append(contents, s.Content)
			}
		}
		docs = append(docs, Doc{ID: e.ID, Text: strings.Join(contents, "\n")})
	}
	c.key, c.index = key, New(docs)
	return c.index
}
