package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/asheswook/topictree/internal/auth"
	"github.com/asheswook/topictree/internal/chatgpt"
	"github.com/asheswook/topictree/internal/clef"
	"github.com/asheswook/topictree/internal/embed"
	"github.com/asheswook/topictree/internal/fncall"
	"github.com/asheswook/topictree/internal/llm"
	"github.com/asheswook/topictree/internal/tree"
	"github.com/asheswook/topictree/internal/workersai"
)

// Growth providers, in the order serve lists them. The name is the one the
// credential is stored under and --growth takes.
const (
	provChatGPT    = "chatgpt"
	provClaudeCLI  = "claude-cli"
	provCLIProxy   = "cliproxy"
	provAnthropic  = "anthropic"
	provOpenAI     = "openai"
	provCloudflare = "cloudflare"
)

// growthProviders are the providers that can grow the tree. opencode (a
// relay through the OpenCode plugin) is not built yet (docs/LOGIN.md).
var growthProviders = []string{provChatGPT, provClaudeCLI, provCLIProxy, provAnthropic, provOpenAI}

// preset is a provider's default models. It is the one table of model
// choices; --growth-model, --aux-model and --effort override it.
type preset struct {
	// Growth is the growth model and Effort its reasoning effort ("" for none).
	Growth, Effort string
	// Aux is the recall auxiliary model and AuxEffort its effort.
	Aux, AuxEffort string
	// GrowthTimeout bounds one growth call; AuxTimeout one auxiliary call.
	GrowthTimeout, AuxTimeout time.Duration
}

// Preset families. cliproxy picks one by the models its proxy serves.
const (
	familyClaude = "claude"
	familyGPT    = "gpt"
)

var (
	claudePreset = preset{Growth: llm.AuxClaudeModel, Aux: llm.AuxClaudeModel, GrowthTimeout: modelTimeout, AuxTimeout: llm.AuxClaudeTimeout}
	gptPreset    = preset{Growth: llm.AuxOpenAIModel, Effort: llm.AuxOpenAIEffort, Aux: llm.AuxOpenAIModel, AuxEffort: llm.AuxOpenAIEffort, GrowthTimeout: modelTimeout, AuxTimeout: llm.AuxOpenAITimeout}
)

// presets maps a provider (cliproxy: "cliproxy/<family>") to its preset.
var presets = map[string]preset{
	provChatGPT: gptPreset,
	// claude -p starts a process and a session per call: growth gets a
	// minute, and recall's auxiliary call (on the prompt's critical path)
	// 6 s, used only when no faster route is connected.
	provClaudeCLI:                     {Growth: llm.AuxClaudeModel, Aux: llm.AuxClaudeModel, GrowthTimeout: llm.ClaudeCLITimeout, AuxTimeout: 6 * time.Second},
	provCLIProxy + "/" + familyClaude: claudePreset,
	provCLIProxy + "/" + familyGPT:    gptPreset,
	provAnthropic:                     claudePreset,
	provOpenAI:                        gptPreset,
}

// familyOf is a model's preset family: claude-* is Claude, anything else GPT.
func familyOf(model string) string {
	if strings.HasPrefix(model, "claude") {
		return familyClaude
	}
	return familyGPT
}

// presetFor returns the preset of a stored credential.
func presetFor(provider string, c auth.Credential) preset {
	if provider == provCLIProxy {
		return presets[provCLIProxy+"/"+familyOf(c.Model)]
	}
	return presets[provider]
}

// route is one connected growth provider's clients.
type route struct {
	provider string
	growth   fncall.Model
	aux      fncall.Model
	// growthModel and auxModel name the models, for the startup note.
	growthModel, auxModel string
	auxTimeout            time.Duration
}

// overrides are the --growth-model, --aux-model and --effort flags.
type overrides struct {
	GrowthModel, AuxModel, Effort string
}

// newRoute builds the clients of provider from its stored credential.
func newRoute(provider string, cred auth.Credential, st *auth.Store, o overrides) (route, error) {
	p := presetFor(provider, cred)
	growthModel, effort := p.Growth, p.Effort
	if cred.Model != "" {
		growthModel = cred.Model
	}
	if o.GrowthModel != "" {
		growthModel = o.GrowthModel
	}
	if o.Effort != "" {
		effort = o.Effort
	}
	auxModel := p.Aux
	if o.AuxModel != "" {
		auxModel = o.AuxModel
	}
	growthHTTP := &http.Client{Timeout: p.GrowthTimeout + 5*time.Second}
	auxHTTP := &http.Client{Timeout: p.AuxTimeout + 5*time.Second}
	r := route{provider: provider, growthModel: growthModel, auxModel: auxModel, auxTimeout: p.AuxTimeout}
	switch provider {
	case provChatGPT:
		tokens := &chatgpt.Tokens{Client: &chatgpt.Client{}, Store: st}
		r.growth = &llm.OpenAI{Token: tokens.Access, Model: growthModel, Effort: effort, HTTP: growthHTTP, Stream: true, NoForce: cred.TextJSON}
		r.aux = &llm.OpenAI{Token: tokens.Access, Model: auxModel, Effort: p.AuxEffort, HTTP: auxHTTP, Stream: true, NoForce: cred.TextJSON}
	case provClaudeCLI:
		r.growth = &llm.ClaudeCLI{Binary: cred.Binary, Model: growthModel, Timeout: p.GrowthTimeout}
		r.aux = &llm.ClaudeCLI{Binary: cred.Binary, Model: auxModel, Timeout: p.AuxTimeout}
	case provCLIProxy:
		base := strings.TrimSuffix(cred.URL, "/") + "/v1"
		if familyOf(growthModel) == familyClaude {
			r.growth = &llm.Anthropic{APIKey: cred.Key, Model: growthModel, BaseURL: base, HTTP: growthHTTP}
		} else {
			r.growth = &llm.OpenAI{APIKey: cred.Key, Model: growthModel, Effort: effort, BaseURL: base, HTTP: growthHTTP}
		}
		if familyOf(auxModel) == familyClaude {
			r.aux = &llm.Anthropic{APIKey: cred.Key, Model: auxModel, BaseURL: base, HTTP: auxHTTP}
		} else {
			r.aux = &llm.OpenAI{APIKey: cred.Key, Model: auxModel, Effort: p.AuxEffort, BaseURL: base, HTTP: auxHTTP}
		}
	case provAnthropic:
		r.growth = &llm.Anthropic{APIKey: cred.Key, Model: growthModel, BaseURL: cred.URL, HTTP: growthHTTP}
		r.aux = &llm.Anthropic{APIKey: cred.Key, Model: auxModel, BaseURL: cred.URL, HTTP: auxHTTP}
	case provOpenAI:
		r.growth = &llm.OpenAI{APIKey: cred.Key, Model: growthModel, Effort: effort, BaseURL: cred.URL, HTTP: growthHTTP}
		r.aux = &llm.OpenAI{APIKey: cred.Key, Model: auxModel, Effort: p.AuxEffort, BaseURL: cred.URL, HTTP: auxHTTP}
	default:
		return route{}, fmt.Errorf("unknown growth provider %q", provider)
	}
	return r, nil
}

// connected returns the growth providers stored in st, in growthProviders
// order.
func connected(ctx context.Context, st *auth.Store) (map[string]auth.Credential, []string, error) {
	creds := map[string]auth.Credential{}
	var names []string
	for _, p := range growthProviders {
		c, err := st.Get(ctx, p)
		if errors.Is(err, auth.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		creds[p] = c
		names = append(names, p)
	}
	return creds, names, nil
}

// pickGrowth chooses the growth provider: the one asked for, else the only
// one connected. Several connected without a choice is an error naming them.
func pickGrowth(asked string, names []string) (string, error) {
	if asked != "" {
		if !slices.Contains(growthProviders, asked) {
			return "", fmt.Errorf("--growth %q: want one of %s", asked, strings.Join(growthProviders, ", "))
		}
		if !slices.Contains(names, asked) {
			return "", fmt.Errorf("--growth %s is not connected: run topictree login %s", asked, loginName(asked))
		}
		return asked, nil
	}
	switch len(names) {
	case 0:
		return "", nil
	case 1:
		return names[0], nil
	}
	return "", fmt.Errorf("several growth providers are connected (%s): choose one with --growth, $TOPICTREE_GROWTH or \"growth\" in the config file", strings.Join(names, ", "))
}

// loginName is the topictree login argument that connects provider.
func loginName(provider string) string {
	if provider == provClaudeCLI {
		return "claude"
	}
	return provider
}

// newModels builds the model clients from the configuration and the stored
// credentials. It fails with *missingModelsError unless growth, embedding
// and the judge are all connected.
func newModels(ctx context.Context, c config) (models, error) {
	var m models
	st, err := c.store()
	if err != nil {
		return m, err
	}
	account, token, cfBase := c.CFAccount, c.CFToken, ""
	var cfTokens func(context.Context) (string, error)
	if account == "" || token == "" {
		cred, err := st.Get(ctx, provCloudflare)
		switch {
		case err == nil:
			account, token, cfBase = cred.Account, cred.Key, cred.URL
			if cred.Binary != "" { // wrangler's OAuth token, refreshed by wrangler
				cfTokens = wranglerTokens(cred.Binary)
			}
		case !errors.Is(err, auth.ErrNotFound):
			return m, err
		}
	}
	if account != "" && (token != "" || cfTokens != nil) {
		ai := func(timeout time.Duration) workersai.Client {
			return workersai.Client{Account: account, Token: token, TokenFunc: cfTokens, BaseURL: cfBase, HTTP: &http.Client{Timeout: timeout}}
		}
		m.Embed = (&embed.Client{AI: ai(embed.Timeout)}).Embed
		m.Judge = &clef.Client{AI: ai(2 * tree.ClefTimeout)}
		m.JudgeConfidence = tree.ClefConfidence
		if c.JudgeConfidence != 0 {
			m.JudgeConfidence = c.JudgeConfidence
		}
	}

	creds, names, err := connected(ctx, st)
	if err != nil {
		return m, err
	}
	provider, err := pickGrowth(c.Growth, names)
	if err != nil {
		return m, err
	}
	if provider != "" {
		o := overrides{GrowthModel: c.GrowthModel, AuxModel: c.AuxModel, Effort: c.Effort}
		r, err := newRoute(provider, creds[provider], st, o)
		if err != nil {
			return m, err
		}
		m.Growth, m.Aux, m.AuxTimeout = r.growth, r.aux, r.auxTimeout
		auxNote := fmt.Sprintf("%s %s", provider, r.auxModel)
		// claude -p is slow on recall's critical path: a faster connected
		// route answers the auxiliary question instead.
		if provider == provClaudeCLI {
			for _, p := range names {
				if p == provClaudeCLI {
					continue
				}
				fast, err := newRoute(p, creds[p], st, overrides{AuxModel: c.AuxModel})
				if err != nil {
					return m, err
				}
				m.Aux, m.AuxTimeout, auxNote = fast.aux, fast.auxTimeout, fmt.Sprintf("%s %s", p, fast.auxModel)
				break
			}
		}
		m.Notes = append(m.Notes, fmt.Sprintf("growth: %s %s; recall auxiliary: %s", provider, r.growthModel, auxNote))
	}
	return m, m.check()
}
