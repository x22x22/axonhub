package biz

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
)

// 复现生产渠道 qoder-sunline-yfb-ai (id=287) 的真实配置（2026-12-16 从
// llm-gw-1 的 channels.settings 只读导出）：
//
//	supported_models = ["dfmodel"]
//	extraModelPrefix = "qoder"
//	modelMappings    = [{"from": "deepseek-flash", "to": "dfmodel"}]
//	hideOriginalModels = true
//
// 期望：额外模型前缀同样作用于映射别名，且 hideOriginalModels 下只保留带前缀的
// 访问名。裸别名 deepseek-flash 与裸原始模型 dfmodel 都不应命中该渠道。
func TestChannel_GetModelEntries_ExtraPrefixAppliesToMappedAlias(t *testing.T) {
	const prodSettings = `{"proxy": {"type": "disabled"}, "modelMappings": [{"to": "dfmodel", "from": "deepseek-flash"}], "overrideHeaders": null, "extraModelPrefix": "qoder", "hideMappedModels": false, "transformOptions": {"forceArrayInputs": false, "forceArrayInstructions": false, "replaceDeveloperRoleWithSystem": false}, "hideOriginalModels": true, "overrideParameters": "", "autoTrimedModelPrefixes": []}`

	var settings objects.ChannelSettings
	require.NoError(t, json.Unmarshal([]byte(prodSettings), &settings))

	ch := &Channel{
		Channel: &ent.Channel{
			Name:            "qoder-sunline-yfb-ai",
			SupportedModels: []string{"dfmodel"},
			Settings:        &settings,
		},
	}

	entries := ch.GetModelEntries()

	// 只暴露带前缀的访问名。
	require.Contains(t, entries, "qoder/dfmodel")
	require.Contains(t, entries, "qoder/deepseek-flash")
	require.NotContains(t, entries, "deepseek-flash")
	require.NotContains(t, entries, "dfmodel")

	require.Equal(t, "dfmodel", entries["qoder/dfmodel"].ActualModel)
	require.Equal(t, "dfmodel", entries["qoder/deepseek-flash"].ActualModel)

	// 路由判定必须与 entries 一致。
	require.True(t, ch.IsModelSupported("qoder/dfmodel"))
	require.True(t, ch.IsModelSupported("qoder/deepseek-flash"))
	require.False(t, ch.IsModelSupported("deepseek-flash"))
	require.False(t, ch.IsModelSupported("dfmodel"))

	actual, err := ch.ChooseModel("qoder/deepseek-flash")
	require.NoError(t, err)
	require.Equal(t, "dfmodel", actual)
}

// 未开启 hideOriginalModels 时，额外模型前缀是"额外"的：原本的名字（含映射别名）
// 仍然可用，同时新增带前缀的别名，便于在同一渠道下用前缀隔离访问。
func TestChannel_GetModelEntries_ExtraPrefixMappedAliasAdditive(t *testing.T) {
	ch := &Channel{
		Channel: &ent.Channel{
			SupportedModels: []string{"dfmodel"},
			Settings: &objects.ChannelSettings{
				ExtraModelPrefix: "qoder",
				ModelMappings: []objects.ModelMapping{
					{From: "deepseek-flash", To: "dfmodel"},
				},
			},
		},
	}

	entries := ch.GetModelEntries()

	require.Contains(t, entries, "dfmodel")
	require.Contains(t, entries, "qoder/dfmodel")
	require.Contains(t, entries, "deepseek-flash")
	require.Contains(t, entries, "qoder/deepseek-flash")
	require.Equal(t, "dfmodel", entries["qoder/deepseek-flash"].ActualModel)
}

// 生产渠道 106/268/281/284 的别名本身就带前缀（如 "cc/deepseek-flash"）。
// 额外模型前缀不得再叠加一层（不能出现 "cc/cc/deepseek-flash"）。
func TestChannel_GetModelEntries_ExtraPrefixDoesNotDoublePrefixAlias(t *testing.T) {
	ch := &Channel{
		Channel: &ent.Channel{
			SupportedModels: []string{"deepseek-v4-pro", "deepseek-flash"},
			Settings: &objects.ChannelSettings{
				ExtraModelPrefix: "cc",
				ModelMappings: []objects.ModelMapping{
					{From: "cc/deepseek-v4.1-flash", To: "deepseek-flash"},
				},
				HideOriginalModels: true,
			},
		},
	}

	entries := ch.GetModelEntries()

	require.Contains(t, entries, "cc/deepseek-v4-pro")
	require.Contains(t, entries, "cc/deepseek-flash")
	require.Contains(t, entries, "cc/deepseek-v4.1-flash")
	require.NotContains(t, entries, "cc/cc/deepseek-v4.1-flash")
	require.NotContains(t, entries, "deepseek-v4.1-flash")
	require.NotContains(t, entries, "deepseek-flash")
	require.NotContains(t, entries, "deepseek-v4-pro")
}
