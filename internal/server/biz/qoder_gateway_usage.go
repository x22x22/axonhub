package biz

import (
	"context"
	"fmt"
	"time"

	"entgo.io/ent/dialect/sql"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/predicate"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm"
)

const (
	// qoderGatewayUsageWindowDays bounds the aggregation window. The usage_logs
	// table has no index on format, so an unbounded aggregate would scan every row.
	qoderGatewayUsageWindowDays = 30
	// qoderGatewayUsageStatLimit caps how many API keys are returned.
	qoderGatewayUsageStatLimit = 200
)

// QoderGatewayUsageFormat is the request format recorded for Qoder gateway traffic.
//
// It is not an llm.APIFormat: the payload is Qoder's own encoding and is forwarded
// untouched. The distinct value keeps these rows separable from the OpenAI/Anthropic
// traffic in the request and usage listings.
const QoderGatewayUsageFormat = "qoder/agent_chat_generation"

// QoderGatewayUsage is one Qoder chat turn as reported by the upstream stream.
type QoderGatewayUsage struct {
	APIKeyID         int
	ProjectID        int
	Model            string
	PromptTokens     int64
	CompletionTokens int64
	TotalTokens      int64
	CachedTokens     int64
	ReasoningTokens  int64
	Credits          float64
	ClientIP         string
	DurationMs       int64
	FirstTokenMs     int64
}

// RecordQoderGatewayUsage persists one Qoder chat turn as a request plus a usage log,
// so the tokens are attributable to the axonhub API key that owns the session.
//
// The Qoder payload is opaque and intentionally not stored: only the usage numbers are
// kept, which is what per-key accounting needs.
func (s *UsageLogService) RecordQoderGatewayUsage(ctx context.Context, usage QoderGatewayUsage) (*ent.UsageLog, error) {
	if usage.Model == "" {
		usage.Model = "unknown"
	}

	ctx = authz.WithSystemBypass(ctx, "qoder-gateway-usage")
	client := s.entFromContext(ctx)

	mut := client.Request.Create().
		SetProjectID(usage.ProjectID).
		SetModelID(usage.Model).
		SetFormat(QoderGatewayUsageFormat).
		SetSource(request.SourceAPI).
		SetStatus(request.StatusCompleted).
		SetStream(true).
		SetClientIP(usage.ClientIP).
		// The body is Qoder's private encoding and can reach hundreds of kilobytes;
		// storing it would only duplicate data the gateway is not allowed to parse.
		SetRequestHeaders(objects.JSONRawMessage([]byte("{}"))).
		SetRequestBody(objects.JSONRawMessage([]byte("{}")))

	if usage.APIKeyID > 0 {
		mut = mut.SetAPIKeyID(usage.APIKeyID)
	}

	if usage.DurationMs > 0 {
		mut = mut.SetMetricsLatencyMs(usage.DurationMs)
	}

	if usage.FirstTokenMs > 0 {
		mut = mut.SetMetricsFirstTokenLatencyMs(usage.FirstTokenMs)
	}

	req, err := mut.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to create qoder gateway request: %w", err)
	}

	llmUsage := &llm.Usage{
		PromptTokens:     usage.PromptTokens,
		CompletionTokens: usage.CompletionTokens,
		TotalTokens:      usage.TotalTokens,
		PromptTokensDetails: &llm.PromptTokensDetails{
			CachedTokens: usage.CachedTokens,
		},
		CompletionTokensDetails: &llm.CompletionTokensDetails{
			ReasoningTokens: usage.ReasoningTokens,
		},
	}

	params := CreateUsageLogParams{
		RequestID:     req.ID,
		ProjectID:     usage.ProjectID,
		ChannelID:     0,
		ActualModelID: usage.Model,
		Usage:         llmUsage,
		Source:        usagelog.SourceAPI,
		Format:        QoderGatewayUsageFormat,
		// Qoder gateway traffic has no channel, so there is no price to look up.
		SkipCostCalculation: true,
	}

	if usage.APIKeyID > 0 {
		apiKeyID := usage.APIKeyID
		params.APIKeyID = &apiKeyID
	}

	return s.CreateUsageLog(ctx, params)
}

// QoderGatewayUsageStat is the aggregated Qoder usage of one axonhub API key.
type QoderGatewayUsageStat struct {
	APIKeyID         int    `json:"api_key_id"`
	APIKeyName       string `json:"api_key_name"`
	Requests         int64  `json:"requests"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
	TotalTokens      int64  `json:"total_tokens"`
	CachedTokens     int64  `json:"cached_tokens"`
	ReasoningTokens  int64  `json:"reasoning_tokens"`
}

// QoderGatewayUsageStats aggregates the recorded Qoder usage per API key.
//
// It reads with a system bypass so the admin page can show the totals without
// re-deriving them from the request listings; the caller is responsible for the
// authorization decision (scope check and project scoping).
//
// projectID restricts the result to one project; pass 0 for an installation-wide
// view. Only the last qoderGatewayUsageWindowDays of rows are aggregated so the
// query keeps using the api_key_id/created_at index instead of scanning the table.
func (s *UsageLogService) QoderGatewayUsageStats(ctx context.Context, projectID int) ([]QoderGatewayUsageStat, error) {
	ctx = authz.WithSystemBypass(ctx, "qoder-gateway-usage-stats")
	client := s.entFromContext(ctx)

	type queryResult struct {
		APIKeyID         int   `json:"api_key_id"`
		Requests         int64 `json:"requests"`
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
		TotalTokens      int64 `json:"total_tokens"`
		CachedTokens     int64 `json:"cached_tokens"`
		ReasoningTokens  int64 `json:"reasoning_tokens"`
	}

	var results []queryResult

	since := time.Now().AddDate(0, 0, -qoderGatewayUsageWindowDays)

	predicates := []predicate.UsageLog{
		usagelog.FormatEQ(QoderGatewayUsageFormat),
		usagelog.APIKeyIDNotNil(),
		usagelog.CreatedAtGTE(since),
	}

	if projectID > 0 {
		predicates = append(predicates, usagelog.ProjectIDEQ(projectID))
	}

	err := client.UsageLog.Query().
		Where(predicates...).
		Modify(func(sel *sql.Selector) {
			sel.Select(
				sel.C(usagelog.FieldAPIKeyID),
				sql.As(sql.Count("*"), "requests"),
				sql.As(sql.Sum(sel.C(usagelog.FieldPromptTokens)), "prompt_tokens"),
				sql.As(sql.Sum(sel.C(usagelog.FieldCompletionTokens)), "completion_tokens"),
				sql.As(sql.Sum(sel.C(usagelog.FieldTotalTokens)), "total_tokens"),
				sql.As(sql.Sum(sel.C(usagelog.FieldPromptCachedTokens)), "cached_tokens"),
				sql.As(sql.Sum(sel.C(usagelog.FieldCompletionReasoningTokens)), "reasoning_tokens"),
			).GroupBy(sel.C(usagelog.FieldAPIKeyID)).
				OrderBy(sql.Desc("requests")).
				Limit(qoderGatewayUsageStatLimit)
		}).
		Scan(ctx, &results)
	if err != nil {
		return nil, fmt.Errorf("failed to query qoder gateway usage: %w", err)
	}

	if len(results) == 0 {
		return []QoderGatewayUsageStat{}, nil
	}

	ids := make([]int, 0, len(results))
	for _, r := range results {
		ids = append(ids, r.APIKeyID)
	}

	keys, err := client.APIKey.Query().Where(apikey.IDIn(ids...)).All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to load api keys for qoder gateway usage: %w", err)
	}

	names := make(map[int]string, len(keys))
	for _, key := range keys {
		names[key.ID] = key.Name
	}

	stats := make([]QoderGatewayUsageStat, 0, len(results))
	for _, r := range results {
		stats = append(stats, QoderGatewayUsageStat{
			APIKeyID:         r.APIKeyID,
			APIKeyName:       names[r.APIKeyID],
			Requests:         r.Requests,
			PromptTokens:     r.PromptTokens,
			CompletionTokens: r.CompletionTokens,
			TotalTokens:      r.TotalTokens,
			CachedTokens:     r.CachedTokens,
			ReasoningTokens:  r.ReasoningTokens,
		})
	}

	return stats, nil
}
