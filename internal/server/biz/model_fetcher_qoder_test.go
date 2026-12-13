package biz

import (
	"testing"

	"github.com/looplj/axonhub/llm/transformer/qoder"
)

func TestBuildQoderIdentifiers(t *testing.T) {
	models := []qoder.CatalogModel{
		{ID: "dfmodel", DisplayName: "DeepSeek-Flash"},
		{ID: "dmodel", DisplayName: "DeepSeek-V4-Pro"},
		{ID: "auto", DisplayName: "auto"},
		{ID: "key_a", DisplayName: "Shared", NameAmbiguous: true},
		{ID: "plain", DisplayName: ""},
	}

	got := buildQoderIdentifiers(models)

	if len(got) != len(models) {
		t.Fatalf("条目数 = %d, want %d（一个模型一个条目）", len(got), len(models))
	}

	want := map[string]string{
		"dfmodel": "DeepSeek-Flash",
		"dmodel":  "DeepSeek-V4-Pro",
		"auto":    "",
		"key_a":   "",
		"plain":   "",
	}

	seen := map[string]struct{}{}

	for _, identifier := range got {
		if _, dup := seen[identifier.ID]; dup {
			t.Errorf("id %q 重复出现", identifier.ID)
		}

		seen[identifier.ID] = struct{}{}

		expected, ok := want[identifier.ID]
		if !ok {
			t.Errorf("意外的 id: %q", identifier.ID)
			continue
		}

		if identifier.Name != expected {
			t.Errorf("%s 的 name = %q, want %q", identifier.ID, identifier.Name, expected)
		}
	}
}

// A model must never be listed twice under its key and its display name.
func TestBuildQoderIdentifiersDoesNotDuplicateModels(t *testing.T) {
	models := []qoder.CatalogModel{
		{ID: "dfmodel", DisplayName: "DeepSeek-Flash"},
		{ID: "qmodel_latest", DisplayName: "Qwen4-Max"},
	}

	got := buildQoderIdentifiers(models)

	for _, identifier := range got {
		if identifier.ID == "DeepSeek-Flash" || identifier.ID == "Qwen4-Max" {
			t.Errorf("display_name %q 不应作为独立条目出现", identifier.ID)
		}
	}

	if len(got) != 2 {
		t.Errorf("条目数 = %d, want 2", len(got))
	}
}

// Every entry must carry a routable key even when its label is dropped.
func TestBuildQoderIdentifiersAlwaysKeepsKey(t *testing.T) {
	models := []qoder.CatalogModel{
		{ID: "key_a", DisplayName: "Shared", NameAmbiguous: true},
		{ID: "key_b", DisplayName: "Shared", NameAmbiguous: true},
		{ID: "same", DisplayName: "same"},
	}

	got := buildQoderIdentifiers(models)

	if len(got) != 3 {
		t.Fatalf("条目数 = %d, want 3", len(got))
	}

	for _, identifier := range got {
		if identifier.ID == "" {
			t.Error("条目的 id 不能为空")
		}

		if identifier.Name != "" {
			t.Errorf("%s 的 name = %q, want 空（歧义或与 key 相同）", identifier.ID, identifier.Name)
		}
	}
}
