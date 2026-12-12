package qoder

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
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

// model returns the catalog entry for a model key, or nil when discovery failed
// or the model is not advertised.
func (m *tokenManager) model(ctx context.Context, key, baseURL, modelKey string) *CatalogModel {
	models := m.models(ctx, key, baseURL)
	if models == nil {
		return nil
	}

	model, ok := models[modelKey]
	if !ok {
		return nil
	}

	return &model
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

	return models, nil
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

	return CatalogModel{
		ID:              id,
		DisplayName:     displayName,
		Source:          source,
		IsReasoning:     resolveThinking(entry),
		SupportsImages:  entry.IsVL,
		MaxInputTokens:  entry.MaxInputTokens,
		MaxOutputTokens: maxOutput,
		ContextOptions:  options,
	}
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
