package biz

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/project"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/llm"
)

// TestCreateUsageLog_SkipCostCalculation covers traffic that has no channel, such as
// the Qoder gateway endpoint.
//
// The service is built with a nil ChannelService on purpose: GetEnabledChannel
// dereferences the receiver, so any price lookup would panic. Passing
// SkipCostCalculation must therefore skip the lookup entirely instead of logging a
// "channel not enabled for cost calculation" warning for a channel that cannot exist.
func TestCreateUsageLog_SkipCostCalculation(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	p, err := client.Project.Create().
		SetName("test-project").
		SetStatus(project.StatusActive).
		Save(ctx)
	require.NoError(t, err)

	req, err := client.Request.Create().
		SetProjectID(p.ID).
		SetModelID("auto").
		SetStatus(request.StatusCompleted).
		SetRequestBody(objects.JSONRawMessage([]byte(`{}`))).
		Save(ctx)
	require.NoError(t, err)

	systemService := NewSystemService(SystemServiceParams{
		CacheConfig: xcache.Config{},
		Ent:         client,
	})
	svc := NewUsageLogService(client, systemService, nil)

	created, err := svc.CreateUsageLog(ctx, CreateUsageLogParams{
		RequestID:           req.ID,
		ProjectID:           p.ID,
		ChannelID:           0,
		ActualModelID:       "auto",
		Usage:               &llm.Usage{PromptTokens: 10, CompletionTokens: 20, TotalTokens: 30},
		Source:              usagelog.SourceAPI,
		Format:              QoderGatewayUsageFormat,
		SkipCostCalculation: true,
	})
	require.NoError(t, err)
	require.NotNil(t, created)

	require.Equal(t, int64(10), created.PromptTokens)
	require.Equal(t, int64(20), created.CompletionTokens)
	require.Equal(t, int64(30), created.TotalTokens)
	require.Nil(t, created.TotalCost)
	require.Empty(t, created.CostPriceReferenceID)
}
