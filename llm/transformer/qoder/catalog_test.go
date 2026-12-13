package qoder

import (
	"errors"
	"testing"

	"github.com/looplj/axonhub/llm/transformer/openai"
)

// openaiRequestForTest builds a minimal chat request for a model code.
func openaiRequestForTest(model string) openai.Request {
	content := "hello"

	return openai.Request{
		Model:    model,
		Messages: []openai.Message{{Role: "user", Content: openai.MessageContent{Content: &content}}},
	}
}

func catalogFixture() map[string]CatalogModel {
	return map[string]CatalogModel{
		"dfmodel": {
			ID:            "dfmodel",
			DisplayName:   "DeepSeek-Flash",
			IsReasoning:   true,
			Efforts:       []string{"high", "low", "max"},
			DefaultEffort: "high",
		},
		"dmodel": {
			ID:            "dmodel",
			DisplayName:   "DeepSeek-V4-Pro",
			IsReasoning:   true,
			Efforts:       []string{"high", "max"},
			DefaultEffort: "max",
		},
		"auto": {ID: "auto", DisplayName: "Auto", IsReasoning: true},
	}
}

func TestResolveCatalogModelByKeyAndDisplayName(t *testing.T) {
	models := catalogFixture()

	for _, tc := range []struct {
		requested string
		wantKey   string
		wantErr   error
	}{
		{"dfmodel", "dfmodel", nil},
		{"DeepSeek-Flash", "dfmodel", nil},
		{"deepseek-flash", "dfmodel", nil},
		{"dmodel", "dmodel", nil},
		{"DeepSeek-V4-Pro", "dmodel", nil},
		{"auto", "auto", nil},
		{"Auto", "auto", nil},
		{"DeepSeek-V4", "", errModelNotFound},
		{"", "", errModelNotFound},
	} {
		model, err := resolveCatalogModel(models, tc.requested)

		if tc.wantErr != nil {
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("resolve(%q) err = %v, want %v", tc.requested, err, tc.wantErr)
			}

			continue
		}

		if err != nil {
			t.Errorf("resolve(%q) unexpected error: %v", tc.requested, err)
			continue
		}

		if model.ID != tc.wantKey {
			t.Errorf("resolve(%q) = %q, want %q", tc.requested, model.ID, tc.wantKey)
		}
	}
}

// A display name shared by several models must be refused rather than resolved
// to whichever entry map iteration reaches first.
func TestResolveCatalogModelRejectsAmbiguousName(t *testing.T) {
	models := map[string]CatalogModel{
		"key_a": {ID: "key_a", DisplayName: "Same-Name", NameAmbiguous: true},
		"key_b": {ID: "key_b", DisplayName: "Same-Name", NameAmbiguous: true},
	}

	// Repeated because map iteration order is random: any run that resolved to a
	// model would prove the lookup is non-deterministic.
	for i := 0; i < 200; i++ {
		model, err := resolveCatalogModel(models, "Same-Name")
		if !errors.Is(err, errAmbiguousModelName) {
			t.Fatalf("iteration %d: err = %v, want errAmbiguousModelName (got model %q)", i, err, model.ID)
		}
	}

	// The keys of both models still resolve, so neither becomes unreachable.
	for _, key := range []string{"key_a", "key_b"} {
		model, err := resolveCatalogModel(models, key)
		if err != nil {
			t.Errorf("resolve(%q) unexpected error: %v", key, err)
			continue
		}

		if model.ID != key {
			t.Errorf("resolve(%q) = %q, want itself", key, model.ID)
		}
	}
}

// A key that collides with another model's display name must keep resolving to
// the key: key lookup is exact and takes precedence over the name scan.
func TestResolveCatalogModelKeyWinsOverName(t *testing.T) {
	models := map[string]CatalogModel{
		"real-key":  {ID: "real-key", DisplayName: "other-key"},
		"other-key": {ID: "other-key", DisplayName: "Some Model"},
	}

	model, err := resolveCatalogModel(models, "other-key")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if model.ID != "other-key" {
		t.Errorf("resolved to %q, want the key itself", model.ID)
	}
}

func TestMarkAmbiguousNames(t *testing.T) {
	payload := []byte(`{"assistant":[
	  {"key":"key_a","enable":true,"display_name":"Shared"},
	  {"key":"key_b","enable":true,"display_name":"SHARED"},
	  {"key":"key_c","enable":true,"display_name":"Unique"}
	]}`)

	models, err := parseCatalog(payload)
	if err != nil {
		t.Fatalf("parseCatalog returned error: %v", err)
	}

	byID := map[string]CatalogModel{}
	for _, model := range models {
		byID[model.ID] = model
	}

	for _, id := range []string{"key_a", "key_b"} {
		if !byID[id].NameAmbiguous {
			t.Errorf("%s must be marked ambiguous (case-insensitive collision)", id)
		}
	}

	if byID["key_c"].NameAmbiguous {
		t.Error("key_c must not be marked ambiguous")
	}
}

func TestParseCatalogKeepsDistinctModels(t *testing.T) {
	payload := []byte(`{"assistant":[
	  {"key":"dfmodel","enable":true,"display_name":"DeepSeek-Flash"},
	  {"key":"dmodel","enable":true,"display_name":"DeepSeek-V4-Pro"}
	]}`)

	models, err := parseCatalog(payload)
	if err != nil {
		t.Fatalf("parseCatalog returned error: %v", err)
	}

	for _, model := range models {
		if model.NameAmbiguous {
			t.Errorf("%s must not be marked ambiguous", model.ID)
		}
	}
}

func TestResolveEffort(t *testing.T) {
	dfmodel := catalogFixture()["dfmodel"]
	dmodel := catalogFixture()["dmodel"]
	auto := catalogFixture()["auto"]

	for _, tc := range []struct {
		name        string
		model       CatalogModel
		requested   string
		wantEffort  string
		wantEnabled bool
	}{
		{"supported tier passes through", dfmodel, "low", "low", true},
		{"supported tier high", dfmodel, "high", "high", true},
		{"unsupported tier falls back to default", dfmodel, "medium", "high", true},
		{"unknown tier falls back to default", dfmodel, "xhigh", "high", true},
		{"minimal maps to low", dfmodel, "minimal", "low", true},
		{"minimal without low falls back", dmodel, "minimal", "max", true},
		{"none disables thinking", dfmodel, "none", "none", false},
		{"case insensitive", dfmodel, "HIGH", "high", true},
		{"trimmed", dfmodel, "  low  ", "low", true},
		{"default tier is used for dmodel", dmodel, "medium", "max", true},
		{"model without tiers passes through", auto, "high", "high", true},
		{"model without tiers keeps none", auto, "none", "none", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			effort, enabled := tc.model.ResolveEffort(tc.requested)

			if effort != tc.wantEffort {
				t.Errorf("effort = %q, want %q", effort, tc.wantEffort)
			}

			if enabled != tc.wantEnabled {
				t.Errorf("enabled = %v, want %v", enabled, tc.wantEnabled)
			}
		})
	}
}

func TestResolveEffortsFromCatalogEntry(t *testing.T) {
	payload := []byte(`{"assistant":[{"key":"dfmodel","enable":true,"display_name":"DeepSeek-Flash",
	  "thinking_config":{"enabled":{"is_default":true,"efforts":{"high":{"is_default":true},"max":{},"low":{}}}}}]}`)

	models, err := parseCatalog(payload)
	if err != nil {
		t.Fatalf("parseCatalog returned error: %v", err)
	}

	if len(models) != 1 {
		t.Fatalf("got %d models, want 1", len(models))
	}

	model := models[0]
	if len(model.Efforts) != 3 {
		t.Fatalf("efforts = %v, want three tiers", model.Efforts)
	}

	// The order must be stable so the default fallback is deterministic.
	if model.Efforts[0] != "high" || model.Efforts[1] != "low" || model.Efforts[2] != "max" {
		t.Errorf("efforts = %v, want a sorted order", model.Efforts)
	}

	if model.DefaultEffort != "high" {
		t.Errorf("default effort = %q, want high", model.DefaultEffort)
	}
}

func TestResolveEffortsWithoutDefault(t *testing.T) {
	payload := []byte(`{"assistant":[{"key":"m","enable":true,
	  "thinking_config":{"enabled":{"efforts":{"low":{},"high":{}}}}}]}`)

	models, err := parseCatalog(payload)
	if err != nil {
		t.Fatalf("parseCatalog returned error: %v", err)
	}

	if models[0].DefaultEffort != "high" {
		t.Errorf("default effort = %q, want the first sorted tier", models[0].DefaultEffort)
	}
}

func TestBuildRequestBodyUsesResolvedModelKey(t *testing.T) {
	model := catalogFixture()["dfmodel"]

	req := openaiRequestForTest("DeepSeek-Flash")
	body, err := buildRequestBody(&req, &model, testTask())
	if err != nil {
		t.Fatalf("buildRequestBody returned error: %v", err)
	}

	parsed := decodeRequestBody(t, body)
	if parsed.ModelConfig.Key != "dfmodel" {
		t.Errorf("model_config.key = %q, want the resolved key dfmodel", parsed.ModelConfig.Key)
	}
}

func TestBuildRequestBodyConvertsEffort(t *testing.T) {
	model := catalogFixture()["dfmodel"]

	for _, tc := range []struct {
		requested     string
		wantEffort    string
		wantReasoning bool
	}{
		{"low", "low", true},
		{"medium", "high", true},
		{"none", "none", false},
	} {
		req := openaiRequestForTest("dfmodel")
		req.ReasoningEffort = tc.requested

		body, err := buildRequestBody(&req, &model, testTask())
		if err != nil {
			t.Fatalf("buildRequestBody returned error: %v", err)
		}

		parsed := decodeRequestBody(t, body)

		effort, _ := parsed.Parameters["reasoning_effort"].(string)
		if effort != tc.wantEffort {
			t.Errorf("requested %q: reasoning_effort = %q, want %q", tc.requested, effort, tc.wantEffort)
		}

		if parsed.ModelConfig.IsReasoning != tc.wantReasoning {
			t.Errorf("requested %q: is_reasoning = %v, want %v", tc.requested, parsed.ModelConfig.IsReasoning, tc.wantReasoning)
		}
	}
}
