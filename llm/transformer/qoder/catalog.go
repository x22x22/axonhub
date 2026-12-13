package qoder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/looplj/axonhub/llm/httpclient"
)

// modelListPath is the signed path of the model catalog route.
const modelListPath = "/algo/api/v2/model/list"

// catalogScenes are the surfaces the reference client reads.
//
// A model can launch in the app surface before it reaches the assistant one, so
// reading only `assistant` silently drops a newly added model. `assistant` is
// read first so an `app` copy can never overwrite its permissions or prices.
var catalogScenes = []string{"assistant", "app"}

// ContextOption is one selectable context tier of a model.
type ContextOption struct {
	TokenCount int64
	IsDefault  bool
}

// CatalogModel is one model the gateway advertises.
type CatalogModel struct {
	ID              string
	DisplayName     string
	Source          string
	IsReasoning     bool
	SupportsImages  bool
	MaxInputTokens  int64
	MaxOutputTokens int64
	ContextOptions  map[string]ContextOption

	// Efforts are the reasoning tiers this model accepts, and DefaultEffort the
	// tier the gateway uses when it is handed one it does not know.
	Efforts       []string
	DefaultEffort string

	// NameAmbiguous marks a display name shared by more than one model. Such a
	// name cannot identify a model, so it is refused rather than resolved to
	// whichever entry a map iteration happens to reach first.
	NameAmbiguous bool
}

// effortNone disables thinking entirely.
const effortNone = "none"

var (
	// errModelNotFound means the code matches neither a key nor a display name.
	errModelNotFound = errors.New("qoder: model is not in the gateway catalog")

	// errAmbiguousModelName means more than one model advertises that display name.
	errAmbiguousModelName = errors.New("qoder: display name is shared by more than one model")
)

// resolveCatalogModel looks a requested model code up by key first, then by
// display name.
//
// The upstream only understands its own keys: a display name is silently routed
// to the default pool instead of being rejected, so accepting both spellings
// here is what lets a client call a model by the name it was shown.
//
// A display name that is shared by several models is refused: map iteration
// order is random, so picking one would route the same request to different
// models across runs. The key of every such model still resolves.
func resolveCatalogModel(models map[string]CatalogModel, requested string) (CatalogModel, error) {
	if model, ok := models[requested]; ok {
		return model, nil
	}

	for _, model := range models {
		if !strings.EqualFold(model.DisplayName, requested) {
			continue
		}

		if model.NameAmbiguous {
			return CatalogModel{}, fmt.Errorf("%w: %q", errAmbiguousModelName, requested)
		}

		return model, nil
	}

	return CatalogModel{}, fmt.Errorf("%w: %q", errModelNotFound, requested)
}

// ResolveEffort maps a requested reasoning effort onto one this model accepts.
//
// The upstream does not validate the tier: an unknown one silently falls back to
// the model's default, which hides a client's mistake. Mapping it here keeps the
// fallback deterministic and lets a model without a thinking config pass through.
//
// The `none` tier is forwarded rather than dropped: the upstream only stops
// thinking when it receives that tier, and clearing is_reasoning alone leaves
// reasoning running.
func (m *CatalogModel) ResolveEffort(requested string) (effort string, enabled bool) {
	requested = strings.ToLower(strings.TrimSpace(requested))

	if requested == effortNone {
		return effortNone, false
	}

	if len(m.Efforts) == 0 {
		// The model advertises no tiers, so there is nothing to map onto.
		return requested, m.IsReasoning
	}

	for _, candidate := range m.Efforts {
		if candidate == requested {
			return requested, true
		}
	}

	// OpenAI's lowest tier is spelled differently from Qoder's.
	if requested == "minimal" {
		for _, candidate := range m.Efforts {
			if candidate == "low" {
				return "low", true
			}
		}
	}

	return m.DefaultEffort, true
}

// catalogEntry is one raw entry of a scene.
type catalogEntry struct {
	Key             string                   `json:"key"`
	Enable          *bool                    `json:"enable"`
	DisplayName     string                   `json:"display_name"`
	MaxInputTokens  int64                    `json:"max_input_tokens"`
	MaxOutputTokens int64                    `json:"max_output_tokens"`
	ContextConfig   map[string]contextConfig `json:"context_config"`
	ThinkingConfig  *thinkingConfig          `json:"thinking_config"`
	IsReasoning     bool                     `json:"is_reasoning"`
	Source          string                   `json:"source"`
	IsVL            bool                     `json:"is_vl"`
}

type contextConfig struct {
	TokenCount int64 `json:"token_count"`
	IsDefault  *bool `json:"is_default"`
}

type thinkingConfig struct {
	Enabled  *thinkingState `json:"enabled"`
	Disabled *thinkingState `json:"disabled"`
}

type thinkingState struct {
	IsDefault *bool                  `json:"is_default"`
	Efforts   map[string]effortState `json:"efforts"`
}

type effortState struct {
	IsDefault *bool `json:"is_default"`
}

// CatalogConfig describes how to reach the model catalog.
type CatalogConfig struct {
	BaseURL        string
	IdentityURL    string
	CredentialType CredentialType
	APIKey         string
	HTTPClient     *httpclient.HttpClient
}

// FetchModels returns the models the gateway advertises for one credential.
//
// It resolves the credential first, so a service account key and a personal
// access token both work; the personal token path signs the request with COSY.
func FetchModels(ctx context.Context, cfg CatalogConfig) ([]CatalogModel, error) {
	baseURL := strings.TrimSuffix(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		return nil, fmt.Errorf("qoder: base URL is required")
	}

	identityURL := strings.TrimSuffix(strings.TrimSpace(cfg.IdentityURL), "/")
	if identityURL == "" {
		identityURL = DeriveIdentityURL(baseURL)
	}

	manager := newTokenManager(identityURL, cfg.CredentialType, cfg.HTTPClient)

	credential, err := manager.resolve(ctx, cfg.APIKey)
	if err != nil {
		return nil, err
	}

	return fetchCatalog(ctx, baseURL, credential, manager.doer())
}

// fetchCatalog performs the catalog request with an already-resolved credential.
func fetchCatalog(ctx context.Context, baseURL string, credential *cachedToken, doer httpDoer) ([]CatalogModel, error) {
	requestURL := baseURL + modelListPath

	headers := make(http.Header)
	headers.Set("Accept", "application/json")

	if credential.pat != nil {
		// The catalog is a COSY request, and like every COSY request except the
		// inference stream it must not carry the machine hostname.
		cosyHeaders, err := buildCosyHeaders(nil, requestURL, credential.pat, false)
		if err != nil {
			return nil, err
		}

		for name, values := range cosyHeaders {
			for _, value := range values {
				headers.Add(name, value)
			}
		}
	} else {
		headers.Set("Authorization", "Bearer "+credential.accessToken)
	}

	if doer == nil {
		doer = defaultDoer()
	}

	resp, err := doer.Do(ctx, &httpclient.Request{
		Method:  http.MethodGet,
		URL:     requestURL,
		Query:   url.Values{"Encode": []string{"1"}},
		Headers: headers,
	})
	if err != nil {
		return nil, fmt.Errorf("qoder: model catalog request failed: %w", err)
	}

	return parseCatalog(resp.Body)
}

// catalogTTL bounds how long a discovered catalog is reused.
const catalogTTL = 10 * time.Minute

type catalogSnapshot struct {
	models    map[string]CatalogModel
	expiresAt time.Time
}

// models returns the catalog for a credential, discovering it on first use.
//
// Discovery is best effort: a failure returns nil so a chat request still goes
// out with the model name the caller asked for.
func (m *tokenManager) models(ctx context.Context, key, baseURL string) map[string]CatalogModel {
	id := credentialID(key)

	m.catalogMu.Lock()
	snapshot, ok := m.catalog[id]
	m.catalogMu.Unlock()

	if ok && time.Now().Before(snapshot.expiresAt) {
		return snapshot.models
	}

	value, err, _ := m.catalogFlight.Do(id, func() (any, error) {
		m.catalogMu.Lock()
		snapshot, ok := m.catalog[id]
		m.catalogMu.Unlock()

		if ok && time.Now().Before(snapshot.expiresAt) {
			return snapshot.models, nil
		}

		credential, resolveErr := m.resolve(ctx, key)
		if resolveErr != nil {
			return nil, resolveErr
		}

		discovered, fetchErr := fetchCatalog(ctx, baseURL, credential, m.doer())
		if fetchErr != nil {
			return nil, fetchErr
		}

		index := make(map[string]CatalogModel, len(discovered))
		for _, model := range discovered {
			index[model.ID] = model
		}

		m.catalogMu.Lock()
		m.catalog[id] = catalogSnapshot{models: index, expiresAt: time.Now().Add(catalogTTL)}
		m.catalogMu.Unlock()

		return index, nil
	})
	if err != nil {
		return nil
	}

	models, _ := value.(map[string]CatalogModel)

	return models
}

// parseCatalog normalizes a model list response.
func parseCatalog(body []byte) ([]CatalogModel, error) {
	var scenes map[string][]catalogEntry
	if err := json.Unmarshal(body, &scenes); err != nil {
		return nil, fmt.Errorf("qoder: model catalog is not valid JSON: %w", err)
	}

	var (
		models []CatalogModel
		seen   = map[string]struct{}{}
	)

	for _, scene := range catalogScenes {
		for _, entry := range scenes[scene] {
			if entry.Enable == nil || !*entry.Enable {
				continue
			}

			id := strings.TrimSpace(entry.Key)
			if id == "" {
				continue
			}

			if _, ok := seen[id]; ok {
				continue
			}

			seen[id] = struct{}{}

			models = append(models, normalizeCatalogEntry(id, entry))
		}
	}

	if len(models) == 0 {
		return nil, fmt.Errorf("qoder: model catalog returned no enabled models")
	}

	markAmbiguousNames(models)

	return models, nil
}

// markAmbiguousNames flags every model whose display name is shared with
// another model, compared case-insensitively as resolution does.
//
// Dedup by key does not catch this: two distinct keys can advertise the same
// display name. Marking both keeps lookup deterministic without paying for a
// sort on every request.
func markAmbiguousNames(models []CatalogModel) {
	counts := make(map[string]int, len(models))

	for i := range models {
		name := strings.ToLower(models[i].DisplayName)
		if name == "" {
			continue
		}

		counts[name]++
	}

	for i := range models {
		name := strings.ToLower(models[i].DisplayName)
		if name != "" && counts[name] > 1 {
			models[i].NameAmbiguous = true
		}
	}
}

// normalizeCatalogEntry turns one raw entry into a catalog model.
func normalizeCatalogEntry(id string, entry catalogEntry) CatalogModel {
	options := map[string]ContextOption{}

	for name, raw := range entry.ContextConfig {
		if raw.TokenCount <= 0 {
			continue
		}

		options[name] = ContextOption{
			TokenCount: raw.TokenCount,
			IsDefault:  raw.IsDefault != nil && *raw.IsDefault,
		}
	}

	if len(options) == 0 {
		options = nil
	}

	source := strings.TrimSpace(entry.Source)
	if source == "" {
		source = "system"
	}

	displayName := strings.TrimSpace(entry.DisplayName)
	if displayName == "" {
		displayName = id
	}

	maxOutput := entry.MaxOutputTokens
	if maxOutput <= 0 {
		maxOutput = defaultMaxToken
	}

	efforts, defaultEffort := resolveEfforts(entry)

	return CatalogModel{
		ID:              id,
		DisplayName:     displayName,
		Source:          source,
		IsReasoning:     resolveThinking(entry),
		SupportsImages:  entry.IsVL,
		MaxInputTokens:  entry.MaxInputTokens,
		MaxOutputTokens: maxOutput,
		ContextOptions:  options,
		Efforts:         efforts,
		DefaultEffort:   defaultEffort,
	}
}

// resolveEfforts reads the reasoning tiers a model accepts, in a stable order.
func resolveEfforts(entry catalogEntry) ([]string, string) {
	if entry.ThinkingConfig == nil || entry.ThinkingConfig.Enabled == nil {
		return nil, ""
	}

	raw := entry.ThinkingConfig.Enabled.Efforts
	if len(raw) == 0 {
		return nil, ""
	}

	efforts := make([]string, 0, len(raw))
	defaultEffort := ""

	for name, state := range raw {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" {
			continue
		}

		efforts = append(efforts, name)

		if state.IsDefault != nil && *state.IsDefault {
			defaultEffort = name
		}
	}

	sort.Strings(efforts)

	if defaultEffort == "" && len(efforts) > 0 {
		// No tier is marked default; fall back to the first in a stable order.
		defaultEffort = efforts[0]
	}

	return efforts, defaultEffort
}

// resolveThinking prefers an explicit thinking_config default over the flat flag.
func resolveThinking(entry catalogEntry) bool {
	if entry.ThinkingConfig == nil {
		return entry.IsReasoning
	}

	enabled := entry.ThinkingConfig.Enabled != nil &&
		entry.ThinkingConfig.Enabled.IsDefault != nil &&
		*entry.ThinkingConfig.Enabled.IsDefault
	disabled := entry.ThinkingConfig.Disabled != nil &&
		entry.ThinkingConfig.Disabled.IsDefault != nil &&
		*entry.ThinkingConfig.Disabled.IsDefault

	if enabled == disabled {
		return entry.IsReasoning
	}

	return enabled
}

// contextConfigFor renders the context tiers the request body carries.
//
// The reference client writes them only when exactly one tier is marked default:
// an ambiguous default must not select a request tier.
func contextConfigFor(model *CatalogModel) map[string]any {
	if model == nil || len(model.ContextOptions) == 0 {
		return nil
	}

	defaults := 0

	for _, option := range model.ContextOptions {
		if option.IsDefault {
			defaults++
		}
	}

	if defaults != 1 {
		return nil
	}

	config := make(map[string]any, len(model.ContextOptions))
	for name, option := range model.ContextOptions {
		config[name] = map[string]any{
			"token_count": option.TokenCount,
			"is_default":  option.IsDefault,
		}
	}

	return config
}
