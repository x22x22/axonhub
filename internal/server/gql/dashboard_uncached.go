package gql

// Uncached counterparts of the dashboard resolvers. gqlgen regenerates
// dashboard.resolvers.go from the schema and drops anything it does not find
// there, so these hand-written implementations live outside that file.

import (
	"context"
	"fmt"
	"sort"
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"github.com/99designs/gqlgen/graphql"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/ent/schema/schematype"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xtime"
	"github.com/samber/lo"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

func (r *queryResolver) dashboardOverviewUncached(ctx context.Context) (*DashboardOverview, error) {

	// Initialize response with defaults to handle partial failures gracefully
	stats := &DashboardOverview{
		TotalRequests:       0,
		FailedRequests:      0,
		AverageResponseTime: nil,
	}

	// Get total and failed requests in a single query by status grouping
	var statusCounts []requestStatusCount

	useViews := r.dashboardStatsViewsAvailable(ctx)
	if useViews {
		viewCounts, viewErr := r.dashboardOverviewFromViews(ctx)
		if viewErr != nil {
			log.Warn(ctx, "failed to count requests by status from stats views, falling back to detail",
				log.Cause(viewErr))

			useViews = false
		} else {
			statusCounts = viewCounts
		}
	}

	if !useViews {
		if err := r.client.Request.Query().
			GroupBy(request.FieldStatus).
			Aggregate(ent.Count()).
			Scan(ctx, &statusCounts); err != nil {
			log.Warn(ctx, "failed to count requests by status", log.Cause(err))
		}
	}

	for _, sc := range statusCounts {
		stats.TotalRequests += sc.Count
		if sc.Status == request.StatusFailed {
			stats.FailedRequests = sc.Count
		}
	}

	// Get request stats using the dedicated resolver
	if requestStats, err := r.RequestStats(ctx); err != nil {
		log.Warn(ctx, "failed to get request stats", log.Cause(err))
		// Set a default empty RequestStats if there's an error
		stats.RequestStats = &RequestStats{
			RequestsToday:     0,
			RequestsThisWeek:  0,
			RequestsLastWeek:  0,
			RequestsThisMonth: 0,
		}
	} else {
		stats.RequestStats = requestStats
	}

	// TODO: Calculate average response time from request execution data
	// This would require additional database schema changes to store response times

	return stats, nil
}

func (r *queryResolver) requestStatsByChannelUncached(ctx context.Context, timeWindow *string) ([]*RequestStatsByChannel, error) {

	since, applyFilter := r.parseTimeWindow(ctx, timeWindow)

	var results []channelStats

	useViews := r.dashboardStatsViewsAvailable(ctx)
	if useViews {
		viewResults, viewErr := r.requestStatsByChannelFromViews(ctx, since, applyFilter)
		if viewErr != nil {
			log.Warn(ctx, "Failed to read request stats by channel from stats views, falling back to detail tables",
				log.Cause(viewErr))

			useViews = false
		} else {
			results = viewResults
		}
	}

	if !useViews {
		// Aggregate by channel directly in the database using usage_logs table joined with channels
		err := r.client.UsageLog.Query().
			Modify(func(s *sql.Selector) {
				channelTable := sql.Table(channel.Table)
				s.Join(channelTable).On(
					s.C(usagelog.FieldChannelID),
					channelTable.C(channel.FieldID),
				)

				// Filter: only non-deleted channels
				s.Where(sql.EQ(channelTable.C(channel.FieldDeletedAt), 0))

				// Apply time window filter when provided
				if applyFilter {
					s.Where(sql.GTE(s.C(usagelog.FieldCreatedAt), since))
				}

				// Group by channel fields to get names and types directly
				s.GroupBy(channelTable.C(channel.FieldName))

				// Select fields: channel name, type and the count of logs
				s.Select(
					sql.As(channelTable.C(channel.FieldName), "channel_name"),
					sql.As(sql.Count(s.C(usagelog.FieldID)), "count"),
				)

				// Order by count descending and limit to top 10
				s.OrderBy(sql.Desc("count")).Limit(10)
			}).
			Scan(ctx, &results)
		if err != nil {
			return nil, fmt.Errorf("failed to get requests by channel: %w", err)
		}
	}

	// Build response directly from aggregated results
	return lo.Map(results, func(item channelStats, _ int) *RequestStatsByChannel {
		return &RequestStatsByChannel{
			ChannelName: item.ChannelName,
			Count:       item.Count,
		}
	}), nil
}

func (r *queryResolver) requestStatsByAPIKeyUncached(ctx context.Context, timeWindow *string) ([]*RequestStatsByAPIKey, error) {

	since, applyFilter := r.parseTimeWindow(ctx, timeWindow)

	var results []apiKeyStats

	useViews := r.dashboardStatsViewsAvailable(ctx)
	if useViews {
		viewResults, viewErr := r.requestStatsByAPIKeyFromViews(ctx, since, applyFilter)
		if viewErr != nil {
			log.Warn(ctx, "Failed to read request stats by API key from stats views, falling back to detail tables",
				log.Cause(viewErr))

			useViews = false
		} else {
			results = viewResults
		}
	}

	if !useViews {
		query := r.client.UsageLog.Query().
			Where(usagelog.APIKeyIDNotNil())

		// Apply time window filter when provided
		if applyFilter {
			query = query.Where(usagelog.CreatedAtGTE(since))
		}

		err := query.
			GroupBy(usagelog.FieldAPIKeyID).
			Aggregate(ent.As(ent.Count(), "request_count")).
			Scan(ctx, &results)
		if err != nil {
			return nil, fmt.Errorf("failed to get requests by API key: %w", err)
		}
	}

	if len(results) == 0 {
		return []*RequestStatsByAPIKey{}, nil
	}

	// Sort by count (descending) and limit to top 10
	sort.Slice(results, func(i, j int) bool {
		return results[i].Count > results[j].Count
	})

	if len(results) > 10 {
		results = results[:10]
	}

	// Extract API key IDs
	apiKeyIDs := lo.Map(results, func(item apiKeyStats, _ int) int {
		return item.APIKeyID
	})

	// Fetch API key details
	apiKeys, err := r.client.APIKey.Query().
		Where(apikey.IDIn(apiKeyIDs...)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get API keys: %w", err)
	}

	// Create lookup map
	apiKeyMap := lo.SliceToMap(apiKeys, func(ak *ent.APIKey) (int, *ent.APIKey) {
		return ak.ID, ak
	})

	// Build response
	var response []*RequestStatsByAPIKey

	for _, result := range results {
		if ak, exists := apiKeyMap[result.APIKeyID]; exists {
			response = append(response, &RequestStatsByAPIKey{
				APIKeyID:   objects.GUID{Type: "APIKey", ID: result.APIKeyID},
				APIKeyName: ak.Name,
				Count:      result.Count,
			})
		}
	}

	return response, nil
}

func (r *queryResolver) tokenStatsByAPIKeyUncached(ctx context.Context, timeWindow *string) ([]*TokenStatsByAPIKey, error) {

	since, applyFilter := r.parseTimeWindow(ctx, timeWindow)

	var results []tokenStats

	useViews := r.dashboardStatsViewsAvailable(ctx)
	if useViews {
		viewResults, viewErr := r.tokenStatsByAPIKeyFromViews(ctx, since, applyFilter)
		if viewErr != nil {
			log.Warn(ctx, "Failed to read token stats by API key from stats views, falling back to detail tables",
				log.Cause(viewErr))

			useViews = false
		} else {
			results = viewResults
		}
	}

	if !useViews {
		// Database-level aggregation with JOIN
		err := r.client.UsageLog.Query().
			Modify(func(s *sql.Selector) {
				// Join to requests table to get api_key_id
				requestTable := sql.Table(request.Table)
				s.Join(requestTable).On(
					s.C(usagelog.FieldRequestID),
					requestTable.C(request.FieldID),
				)

				// Filter: only requests with non-null api_key_id
				s.Where(sql.NotNull(requestTable.C(request.FieldAPIKeyID)))

				// Apply time window filter when provided
				if applyFilter {
					s.Where(sql.GTE(s.C(usagelog.FieldCreatedAt), since))
				}

				// Group by api_key_id
				s.GroupBy(requestTable.C(request.FieldAPIKeyID))

				// Select aggregations
				s.Select(
					sql.As(requestTable.C(request.FieldAPIKeyID), "api_key_id"),
					sql.As(sql.Sum(s.C(usagelog.FieldPromptTokens)), "input_tokens"),
					sql.As(sql.Sum(s.C(usagelog.FieldCompletionTokens)), "output_tokens"),
					sql.As(fmt.Sprintf("COALESCE(SUM(%s), 0)", s.C(usagelog.FieldPromptCachedTokens)), "cached_tokens"),
					sql.As(fmt.Sprintf("COALESCE(SUM(%s), 0)", s.C(usagelog.FieldCompletionReasoningTokens)), "reasoning_tokens"),
				)
			}).
			Scan(ctx, &results)
		if err != nil {
			return nil, fmt.Errorf("failed to get tokens by API key: %w", err)
		}
	}

	if len(results) == 0 {
		return []*TokenStatsByAPIKey{}, nil
	}

	// Sort by total tokens (descending) and limit to top 3
	sort.Slice(results, func(i, j int) bool {
		totalI := results[i].InputTokens + results[i].OutputTokens + results[i].ReasoningTokens
		totalJ := results[j].InputTokens + results[j].OutputTokens + results[j].ReasoningTokens

		return totalI > totalJ
	})

	if len(results) > 3 {
		results = results[:3]
	}

	// Extract API key IDs
	apiKeyIDs := lo.Map(results, func(item tokenStats, _ int) int {
		return item.APIKeyID
	})

	// Fetch API key details
	apiKeys, err := r.client.APIKey.Query().
		Where(apikey.IDIn(apiKeyIDs...)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get API keys: %w", err)
	}

	// Create lookup map
	apiKeyMap := lo.SliceToMap(apiKeys, func(ak *ent.APIKey) (int, *ent.APIKey) {
		return ak.ID, ak
	})

	// Build response
	var response []*TokenStatsByAPIKey

	for _, result := range results {
		if ak, exists := apiKeyMap[result.APIKeyID]; exists {
			totalTokens := result.InputTokens + result.OutputTokens + result.ReasoningTokens

			response = append(response, &TokenStatsByAPIKey{
				APIKeyID:        objects.GUID{Type: "APIKey", ID: result.APIKeyID},
				APIKeyName:      ak.Name,
				InputTokens:     int(result.InputTokens),
				OutputTokens:    int(result.OutputTokens),
				CachedTokens:    int(result.CachedTokens),
				ReasoningTokens: int(result.ReasoningTokens),
				TotalTokens:     int(totalTokens),
			})
		}
	}

	return response, nil
}

func (r *queryResolver) dailyRequestStatsUncached(ctx context.Context) ([]*DailyRequestStats, error) {

	daysCount := 30

	loc := r.systemService.TimeLocation(ctx)
	nowUTC := xtime.UTCNow()
	nowLocal := nowUTC.In(loc)
	startDateLocal := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, -daysCount+1)
	startDateUTC := startDateLocal.UTC()
	_, offsetSeconds := nowLocal.Zone()

	// Use GROUP BY aggregation for efficient database-level computation
	type dailyStats struct {
		Date   string  `json:"date"`
		Count  int     `json:"total_count"`
		Tokens int     `json:"total_tokens"`
		Cost   float64 `json:"total_cost"`
	}

	var results []dailyStats

	// Use raw SQL for complex GROUP BY with conditional counting
	err := r.client.UsageLog.Query().
		Where(
			usagelog.CreatedAtGTE(startDateUTC),
			usagelog.CreatedAtLT(nowUTC),
		).
		Modify(func(s *sql.Selector) {
			// Build a dialect-specific date expression that returns a string 'YYYY-MM-DD'
			var dateExpr string
			// Use qualified column name to avoid ambiguity when joining
			createdAtCol := s.C(usagelog.FieldCreatedAt)

			switch s.Dialect() {
			case dialect.SQLite:
				dateExpr = fmt.Sprintf("strftime('%%Y-%%m-%%d', datetime(substr(%s, 1, 19), '%+d seconds'))", createdAtCol, offsetSeconds)
			case dialect.MySQL:
				offsetStr := xtime.FormatUTCOffset(offsetSeconds)
				dateExpr = fmt.Sprintf("DATE_FORMAT(CONVERT_TZ(%s, '+00:00', '%s'), '%%Y-%%m-%%d')", createdAtCol, offsetStr)
			case dialect.Postgres:
				dateExpr = fmt.Sprintf("to_char(%s AT TIME ZONE '%s', 'YYYY-MM-DD')", createdAtCol, loc.String())
			default:
				// Fallback to ANSI-ish cast; many DBs accept this, but not guaranteed
				dateExpr = fmt.Sprintf("DATE(%s)", createdAtCol)
			}

			s.Select(
				sql.As(dateExpr, "date"),
				sql.As(sql.Count(s.C(usagelog.FieldID)), "total_count"),
				sql.As(sql.Sum(s.C(usagelog.FieldTotalTokens)), "total_tokens"),
				sql.As(fmt.Sprintf("COALESCE(SUM(%s), 0)", s.C(usagelog.FieldTotalCost)), "total_cost"),
			).
				GroupBy(dateExpr).
				OrderBy("date")
		}).
		Scan(ctx, &results)
	if err != nil {
		return nil, fmt.Errorf("failed to get daily request stats: %w", err)
	}

	// Create a map for fast lookup of aggregated data
	statsMap := lo.SliceToMap(results, func(item dailyStats) (string, dailyStats) {
		return item.Date, item
	})

	// Build complete response with zero values for missing dates
	response := make([]*DailyRequestStats, 0, daysCount)

	for i := range daysCount {
		date := startDateLocal.AddDate(0, 0, i)
		dateStr := date.Format("2006-01-02")

		if stats, exists := statsMap[dateStr]; exists {
			// Use aggregated data from database
			response = append(response, &DailyRequestStats{
				Date:   dateStr,
				Count:  stats.Count,
				Tokens: stats.Tokens,
				Cost:   stats.Cost,
			})
		} else {
			// Fill missing dates with zero values
			response = append(response, &DailyRequestStats{
				Date:   dateStr,
				Count:  0,
				Tokens: 0,
				Cost:   0,
			})
		}
	}

	return response, nil
}

func (r *queryResolver) tokenStatsUncached(ctx context.Context) (*TokenStats, error) {

	// Initialize response with defaults to handle partial failures gracefully
	stats := &TokenStats{
		TotalInputTokensToday:      0,
		TotalOutputTokensToday:     0,
		TotalCachedTokensToday:     0,
		TotalInputTokensThisWeek:   0,
		TotalOutputTokensThisWeek:  0,
		TotalCachedTokensThisWeek:  0,
		TotalInputTokensThisMonth:  0,
		TotalOutputTokensThisMonth: 0,
		TotalCachedTokensThisMonth: 0,
	}

	loc := r.systemService.TimeLocation(ctx)
	period := xtime.GetCalendarPeriods(loc)

	// Helper function to get token sums for a specific time period
	getTokenSums := func(since time.Time) (input, output, cached int) {
		type tokenSums struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
			CachedTokens int `json:"cached_tokens"`
		}

		var records []tokenSums

		err := r.client.UsageLog.Query().
			Where(usagelog.CreatedAtGTE(since)).
			Modify(func(s *sql.Selector) {
				s.Select(
					sql.As(sql.Sum(usagelog.FieldPromptTokens), "input_tokens"),
					sql.As(sql.Sum(usagelog.FieldCompletionTokens), "output_tokens"),
					sql.As(fmt.Sprintf("COALESCE(SUM(%s), 0)", s.C(usagelog.FieldPromptCachedTokens)), "cached_tokens"),
				)
			}).
			Scan(ctx, &records)
		if err != nil || len(records) == 0 {
			log.Warn(ctx, "failed to aggregate token stats", log.Cause(err))
			return 0, 0, 0
		}

		inputVal := records[0].InputTokens
		outputVal := records[0].OutputTokens
		cachedVal := records[0].CachedTokens

		if log.DebugEnabled(ctx) {
			log.Debug(ctx, "token stats query result",
				log.String("since", since.Format("2006-01-02 15:04:05")),
				log.Int("input", inputVal),
				log.Int("output", outputVal),
				log.Int("cached", cachedVal))
		}

		return inputVal, outputVal, cachedVal
	}

	// Get token stats for today
	input, output, cached := getTokenSums(period.Today.Start)
	stats.TotalInputTokensToday = input
	stats.TotalOutputTokensToday = output
	stats.TotalCachedTokensToday = cached

	// Get token stats for this week (calendar week from Monday)
	input, output, cached = getTokenSums(period.ThisWeek.Start)
	stats.TotalInputTokensThisWeek = input
	stats.TotalOutputTokensThisWeek = output
	stats.TotalCachedTokensThisWeek = cached

	// Get token stats for this month (calendar month from 1st)
	input, output, cached = getTokenSums(period.ThisMonth.Start)
	stats.TotalInputTokensThisMonth = input
	stats.TotalOutputTokensThisMonth = output
	stats.TotalCachedTokensThisMonth = cached

	// Get all-time token stats with stale-while-revalidate caching
	allTimeCacheMu.RLock()
	cacheAge := time.Since(allTimeCacheTime)
	cacheExists := allTimeCache != nil
	allTimeCacheMu.RUnlock()

	// Helper function to refresh cache data
	// Returns the stats, the cache timestamp, and any error
	refreshCache := func(ctx context.Context) (*TokenStats, time.Time, error) {
		// Use singleflight to prevent concurrent refresh attempts
		result, err, _ := allTimeRefreshGroup.Do("allTimeTokenStats", func() (interface{}, error) {
			// Query all usage_logs records without time filter
			type allTimeTokenSums struct {
				InputTokens  int `json:"input_tokens"`
				OutputTokens int `json:"output_tokens"`
				CachedTokens int `json:"cached_tokens"`
			}

			var allTimeRecords []allTimeTokenSums

			err := r.client.UsageLog.Query().
				Modify(func(s *sql.Selector) {
					s.Select(
						sql.As(sql.Sum(usagelog.FieldPromptTokens), "input_tokens"),
						sql.As(sql.Sum(usagelog.FieldCompletionTokens), "output_tokens"),
						sql.As(fmt.Sprintf("COALESCE(SUM(%s), 0)", s.C(usagelog.FieldPromptCachedTokens)), "cached_tokens"),
					)
				}).
				Scan(ctx, &allTimeRecords)

			if err != nil || len(allTimeRecords) == 0 {
				return nil, err
			}

			newStats := &TokenStats{
				TotalInputTokensAllTime:  allTimeRecords[0].InputTokens,
				TotalOutputTokensAllTime: allTimeRecords[0].OutputTokens,
				TotalCachedTokensAllTime: allTimeRecords[0].CachedTokens,
			}

			cacheTime := time.Now().UTC()

			allTimeCacheMu.Lock()
			allTimeCache = newStats
			allTimeCacheTime = cacheTime
			allTimeCacheMu.Unlock()

			return &cacheResult{
				stats: newStats,
				time:  cacheTime,
			}, nil
		})

		if err != nil {
			return nil, time.Time{}, err
		}
		cacheRes, ok := result.(*cacheResult)
		if !ok {
			return nil, time.Time{}, fmt.Errorf("unexpected type from singleflight: %T", result)
		}
		return cacheRes.stats, cacheRes.time, nil
	}

	// Stale-while-revalidate logic
	if cacheExists && cacheAge < hardTTL {
		// Cache is valid (within hard TTL)
		// Capture all cache data under a single read lock to prevent race conditions
		allTimeCacheMu.RLock()
		cachedStats := allTimeCache
		lastUpdated := allTimeCacheTime
		allTimeCacheMu.RUnlock()

		// Safe to access cachedStats here since we have a local copy
		stats.TotalInputTokensAllTime = cachedStats.TotalInputTokensAllTime
		stats.TotalOutputTokensAllTime = cachedStats.TotalOutputTokensAllTime
		stats.TotalCachedTokensAllTime = cachedStats.TotalCachedTokensAllTime
		stats.LastUpdated = &lastUpdated

		// If cache is stale (exceeded soft TTL), trigger async refresh
		if cacheAge >= softTTL {
			go func() {
				bgCtx := context.Background()
				if _, _, err := refreshCache(bgCtx); err != nil {
					log.Error(bgCtx, "async all-time token stats cache refresh failed",
						log.Cause(err),
						log.Duration("cache_age", cacheAge),
						log.Duration("soft_ttl", softTTL),
						log.Duration("hard_ttl", hardTTL),
					)
				}
			}()
		}
	} else {
		// Cache is invalid or expired (exceeded hard TTL) - compute synchronously
		newStats, newCacheTime, err := refreshCache(ctx)
		if err != nil || newStats == nil {
			log.Error(ctx, "synchronous all-time token stats aggregation failed - cache exceeded hard TTL",
				log.Cause(err),
				log.Bool("cache_exists", cacheExists),
				log.Duration("cache_age", cacheAge),
				log.Duration("hard_ttl", hardTTL),
			)
			graphql.AddError(ctx, &gqlerror.Error{
				Path:    graphql.GetPath(ctx),
				Message: "Failed to aggregate all-time token statistics",
				Extensions: map[string]interface{}{
					"code": "TOKEN_STATS_ALL_TIME_AGG_FAILED",
				},
			})
			stats.TotalInputTokensAllTime = 0
			stats.TotalOutputTokensAllTime = 0
			stats.TotalCachedTokensAllTime = 0
		} else {
			stats.TotalInputTokensAllTime = newStats.TotalInputTokensAllTime
			stats.TotalOutputTokensAllTime = newStats.TotalOutputTokensAllTime
			stats.TotalCachedTokensAllTime = newStats.TotalCachedTokensAllTime
			stats.LastUpdated = &newCacheTime
		}
	}

	return stats, nil
}

func (r *queryResolver) channelSuccessRatesUncached(ctx context.Context, timeWindow *string, limit *int) ([]*ChannelSuccessRate, error) {

	// Parse time window, default to "day"
	if timeWindow == nil || *timeWindow == "" {
		defaultWindow := "day"
		timeWindow = &defaultWindow
	}
	since, applyFilter := r.parseTimeWindow(ctx, timeWindow)

	// Handle limit parameter (0 means no limit)
	limitCount := 0
	if limit != nil && *limit > 0 {
		limitCount = *limit
	}

	var results []channelExecutionStats

	// Prefer the daily aggregate; it is ~80,000x faster than scanning
	// request_executions (1.2TB of toast). "Today" still comes from the detail
	// table so the numbers are live.
	useViews := r.dashboardStatsViewsAvailable(ctx)
	if useViews {
		viewResults, viewErr := r.channelSuccessRatesFromViews(ctx, since, applyFilter)
		if viewErr != nil {
			log.Warn(ctx, "Failed to read channel success rates from stats views, falling back to detail tables",
				log.Cause(viewErr))

			useViews = false
		} else {
			results = viewResults
		}
	}

	if !useViews {
		// Use raw SQL to aggregate execution stats by channel
		err := r.client.RequestExecution.Query().
			Modify(func(s *sql.Selector) {
				s.Select(
					requestexecution.FieldChannelID,
					sql.As("SUM(CASE WHEN status = 'completed' THEN 1 ELSE 0 END)", "success_count"),
					sql.As("SUM(CASE WHEN status = 'failed' THEN 1 ELSE 0 END)", "failed_count"),
				).
					Where(sql.NotNull(requestexecution.FieldChannelID))

				// Apply time filter
				if applyFilter {
					s.Where(sql.GTE(s.C(requestexecution.FieldCreatedAt), since))
				}

				s.GroupBy(requestexecution.FieldChannelID)
			}).
			Scan(ctx, &results)
		if err != nil {
			return nil, fmt.Errorf("failed to get channel execution stats: %w", err)
		}
	}

	if len(results) == 0 {
		return []*ChannelSuccessRate{}, nil
	}

	// Build response with success rate calculation
	var response []*ChannelSuccessRate

	for _, result := range results {
		totalCount := result.SuccessCount + result.FailedCount

		var successRate float64
		if totalCount > 0 {
			successRate = float64(result.SuccessCount) / float64(totalCount) * 100
		}

		response = append(response, &ChannelSuccessRate{
			ChannelID:       objects.GUID{Type: "Channel", ID: result.ChannelID},
			ChannelName:     "",
			ChannelType:     "",
			ChannelDisabled: false,
			SuccessCount:    result.SuccessCount,
			FailedCount:     result.FailedCount,
			TotalCount:      totalCount,
			SuccessRate:     successRate,
		})
	}

	// Order by total count (descending)
	sort.Slice(response, func(i, j int) bool {
		return response[i].TotalCount > response[j].TotalCount
	})

	// Apply limit
	if limitCount > 0 && len(response) > limitCount {
		response = response[:limitCount]
	}

	// Get channel details for the top channels (including soft-deleted channels)
	channelIDs := lo.Map(response, func(item *ChannelSuccessRate, _ int) int {
		return item.ChannelID.ID
	})

	ctx = schematype.SkipSoftDelete(ctx)

	channels, err := r.client.Channel.Query().
		Where(channel.IDIn(channelIDs...)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get channel details: %w", err)
	}

	channelMap := lo.SliceToMap(channels, func(ch *ent.Channel) (int, *ent.Channel) {
		return ch.ID, ch
	})

	// Fill in channel details
	for _, item := range response {
		if ch, exists := channelMap[item.ChannelID.ID]; exists {
			item.ChannelName = ch.Name
			item.ChannelType = string(ch.Type)
			item.ChannelDisabled = ch.Status != "enabled"
		}
	}

	return response, nil
}

func (r *queryResolver) tokenStatsByChannelUncached(ctx context.Context, timeWindow *string) ([]*TokenStatsByChannel, error) {

	since, applyFilter := r.parseTimeWindow(ctx, timeWindow)

	var results []channelTokenStats

	useViews := r.dashboardStatsViewsAvailable(ctx)
	if useViews {
		viewResults, viewErr := r.tokenStatsByChannelFromViews(ctx, since, applyFilter)
		if viewErr != nil {
			log.Warn(ctx, "Failed to read token stats by channel from stats views, falling back to detail tables",
				log.Cause(viewErr))

			useViews = false
		} else {
			results = viewResults
		}
	}

	if useViews {
		return lo.Map(results, func(item channelTokenStats, _ int) *TokenStatsByChannel {
			totalTokens := item.InputTokens + item.OutputTokens + item.ReasoningTokens

			return &TokenStatsByChannel{
				ChannelName:     item.ChannelName,
				InputTokens:     int(item.InputTokens),
				OutputTokens:    int(item.OutputTokens),
				CachedTokens:    int(item.CachedTokens),
				ReasoningTokens: int(item.ReasoningTokens),
				TotalTokens:     int(totalTokens),
			}
		}), nil
	}

	err := r.client.UsageLog.Query().
		Modify(func(s *sql.Selector) {
			channelTable := sql.Table(channel.Table)
			s.Join(channelTable).On(
				s.C(usagelog.FieldChannelID),
				channelTable.C(channel.FieldID),
			)

			s.Where(sql.EQ(channelTable.C(channel.FieldDeletedAt), 0))

			// Apply time window filter when provided
			if applyFilter {
				s.Where(sql.GTE(s.C(usagelog.FieldCreatedAt), since))
			}

			s.GroupBy(channelTable.C(channel.FieldName))

			s.Select(
				sql.As(channelTable.C(channel.FieldName), "channel_name"),
				sql.As(fmt.Sprintf("COALESCE(SUM(%s), 0)", s.C(usagelog.FieldPromptTokens)), "input_tokens"),
				sql.As(fmt.Sprintf("COALESCE(SUM(%s), 0)", s.C(usagelog.FieldCompletionTokens)), "output_tokens"),
				sql.As(fmt.Sprintf("COALESCE(SUM(%s), 0)", s.C(usagelog.FieldPromptCachedTokens)), "cached_tokens"),
				sql.As(fmt.Sprintf("COALESCE(SUM(%s), 0)", s.C(usagelog.FieldCompletionReasoningTokens)), "reasoning_tokens"),
			)

			s.OrderBy(sql.Desc(fmt.Sprintf("COALESCE(SUM(%s), 0) + COALESCE(SUM(%s), 0) + COALESCE(SUM(%s), 0)",
				s.C(usagelog.FieldPromptTokens),
				s.C(usagelog.FieldCompletionTokens),
				s.C(usagelog.FieldCompletionReasoningTokens))))
			s.Limit(10)
		}).
		Scan(ctx, &results)
	if err != nil {
		return nil, fmt.Errorf("failed to get tokens by channel: %w", err)
	}

	return lo.Map(results, func(item channelTokenStats, _ int) *TokenStatsByChannel {
		totalTokens := item.InputTokens + item.OutputTokens + item.ReasoningTokens

		return &TokenStatsByChannel{
			ChannelName:     item.ChannelName,
			InputTokens:     int(item.InputTokens),
			OutputTokens:    int(item.OutputTokens),
			CachedTokens:    int(item.CachedTokens),
			ReasoningTokens: int(item.ReasoningTokens),
			TotalTokens:     int(totalTokens),
		}
	}), nil
}

func (r *queryResolver) costStatsByChannelUncached(ctx context.Context, timeWindow *string) ([]*CostStatsByChannel, error) {

	since, applyFilter := r.parseTimeWindow(ctx, timeWindow)

	var results []channelCostStats

	useViews := r.dashboardStatsViewsAvailable(ctx)
	if useViews {
		viewResults, viewErr := r.costStatsByChannelFromViews(ctx, since, applyFilter)
		if viewErr != nil {
			log.Warn(ctx, "Failed to read cost stats by channel from stats views, falling back to detail tables",
				log.Cause(viewErr))

			useViews = false
		} else {
			results = viewResults
		}
	}

	if useViews {
		return lo.Map(results, func(item channelCostStats, _ int) *CostStatsByChannel {
			return &CostStatsByChannel{
				ChannelName: item.ChannelName,
				Cost:        item.Cost,
			}
		}), nil
	}

	err := r.client.UsageLog.Query().
		Modify(func(s *sql.Selector) {
			channelTable := sql.Table(channel.Table)
			s.Join(channelTable).On(
				s.C(usagelog.FieldChannelID),
				channelTable.C(channel.FieldID),
			)

			s.Where(sql.EQ(channelTable.C(channel.FieldDeletedAt), 0))

			// Apply time window filtering
			if applyFilter {
				s.Where(sql.GTE(s.C(usagelog.FieldCreatedAt), since))
			}

			s.GroupBy(channelTable.C(channel.FieldName))

			s.Select(
				sql.As(channelTable.C(channel.FieldName), "channel_name"),
				sql.As(fmt.Sprintf("COALESCE(SUM(%s), 0)", s.C(usagelog.FieldTotalCost)), "total_cost"),
			)

			s.OrderBy(sql.Desc("total_cost"))
			s.Limit(10)
		}).
		Scan(ctx, &results)
	if err != nil {
		return nil, fmt.Errorf("failed to get cost by channel: %w", err)
	}

	return lo.Map(results, func(item channelCostStats, _ int) *CostStatsByChannel {
		return &CostStatsByChannel{
			ChannelName: item.ChannelName,
			Cost:        item.Cost,
		}
	}), nil
}

func (r *queryResolver) costStatsByAPIKeyUncached(ctx context.Context, timeWindow *string) ([]*CostStatsByAPIKey, error) {

	since, applyFilter := r.parseTimeWindow(ctx, timeWindow)

	var results []apiKeyCostStats

	useViews := r.dashboardStatsViewsAvailable(ctx)
	if useViews {
		viewResults, viewErr := r.costStatsByAPIKeyFromViews(ctx, since, applyFilter)
		if viewErr != nil {
			log.Warn(ctx, "Failed to read cost stats by API key from stats views, falling back to detail tables",
				log.Cause(viewErr))

			useViews = false
		} else {
			results = viewResults
		}
	}

	if !useViews {
		err := r.client.UsageLog.Query().
			Where(usagelog.APIKeyIDNotNil()).
			Modify(func(s *sql.Selector) {
				// Apply time window filtering
				if applyFilter {
					s.Where(sql.GTE(s.C(usagelog.FieldCreatedAt), since))
				}

				s.GroupBy(s.C(usagelog.FieldAPIKeyID))

				s.Select(
					s.C(usagelog.FieldAPIKeyID),
					sql.As(fmt.Sprintf("COALESCE(SUM(%s), 0)", s.C(usagelog.FieldTotalCost)), "total_cost"),
				)

				s.OrderBy(sql.Desc("total_cost"))
				s.Limit(10)
			}).
			Scan(ctx, &results)
		if err != nil {
			return nil, fmt.Errorf("failed to get cost by API key: %w", err)
		}
	}

	if len(results) == 0 {
		return []*CostStatsByAPIKey{}, nil
	}

	apiKeyIDs := lo.Map(results, func(item apiKeyCostStats, _ int) int {
		return item.APIKeyID
	})

	apiKeys, err := r.client.APIKey.Query().
		Where(apikey.IDIn(apiKeyIDs...)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get API keys: %w", err)
	}

	apiKeyMap := lo.SliceToMap(apiKeys, func(ak *ent.APIKey) (int, *ent.APIKey) {
		return ak.ID, ak
	})

	var response []*CostStatsByAPIKey

	for _, result := range results {
		if ak, exists := apiKeyMap[result.APIKeyID]; exists {
			response = append(response, &CostStatsByAPIKey{
				APIKeyID:   objects.GUID{Type: "APIKey", ID: result.APIKeyID},
				APIKeyName: ak.Name,
				Cost:       result.Cost,
			})
		}
	}

	return response, nil
}
