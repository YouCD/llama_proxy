package store

// store_stats.go 总览统计：滚动窗口聚合 + 全生命周期口径，以及按模型的 token 构成。

import (
	"fmt"

	"llama_proxy/internal/model"
)

func (st *Store) GetStats(f model.RequestFilter) (map[string]any, error) {
	from := f.TimeFrom.UTC()
	to := f.TimeTo.UTC()
	secs := to.Sub(from).Seconds()
	if secs <= 0 {
		secs = 1
	}

	streamSumSQL := `COALESCE(SUM(is_streaming),0)`
	if st.isPostgres {
		streamSumSQL = `COALESCE(SUM(CASE WHEN is_streaming THEN 1 ELSE 0 END),0)`
	}

	var totalRequests int64
	var promptTokens int64
	var cachedTokens int64
	var completionTokens int64
	var totalTokens int64
	var lifetimeRequests int64
	var lifetimeTokens int64
	var lifetimePromptTokens int64
	var lifetimeCachedTokens int64
	var lifetimeCompletionTokens int64
	var reqBytes int64
	var respBytes int64
	var avgPromptMs float64
	var avgCompletionMs float64
	var avgTotalMs float64
	var avgFirstByteMs float64
	var errorsCount int64
	var streamCount int64

	query := `SELECT
		COUNT(*),
		COALESCE(SUM(prompt_tokens),0),
		COALESCE(SUM(cached_prompt_tokens),0),
		COALESCE(SUM(completion_tokens),0),
		COALESCE(SUM(total_tokens),0),
		COALESCE(SUM(request_bytes),0),
		COALESCE(SUM(response_bytes),0),
		COALESCE(AVG(prompt_ms),0),
		COALESCE(AVG(completion_ms),0),
		COALESCE(AVG(total_ms),0),
		COALESCE(AVG(first_byte_ms),0),
		COALESCE(SUM(CASE WHEN status_code >= 400 OR error_text != '' THEN 1 ELSE 0 END),0),
		` + streamSumSQL + `
		FROM requests WHERE 1=1`
	args := []any{}
	query, args = appendRequestFilterSQL(query, args, f, st.isPostgres)

	row := st.db.Raw(query, args...).Row()
	if err := row.Scan(
		&totalRequests,
		&promptTokens,
		&cachedTokens,
		&completionTokens,
		&totalTokens,
		&reqBytes,
		&respBytes,
		&avgPromptMs,
		&avgCompletionMs,
		&avgTotalMs,
		&avgFirstByteMs,
		&errorsCount,
		&streamCount,
	); err != nil {
		return nil, fmt.Errorf("scan stats: %w", err)
	}
	row = st.db.Raw(`SELECT
		COUNT(*),
		COALESCE(SUM(prompt_tokens),0),
		COALESCE(SUM(cached_prompt_tokens),0),
		COALESCE(SUM(completion_tokens),0),
		COALESCE(SUM(total_tokens),0)
		FROM requests`).Row()
	if err := row.Scan(&lifetimeRequests, &lifetimePromptTokens, &lifetimeCachedTokens,
		&lifetimeCompletionTokens, &lifetimeTokens); err != nil {
		return nil, fmt.Errorf("scan lifetime stats: %w", err)
	}

	cacheHitPct := 0.0
	if promptTokens > 0 {
		cacheHitPct = float64(cachedTokens) / float64(promptTokens) * 100
	}

	rpm := float64(totalRequests) / (secs / 60)
	promptTokensPerSec := float64(promptTokens) / secs
	decodeTokensPerSec := float64(completionTokens) / secs
	tokensPerSec := float64(totalTokens) / secs
	errorRate := 0.0
	if totalRequests > 0 {
		errorRate = float64(errorsCount) / float64(totalRequests)
	}

	return map[string]any{
		"hours":                      secs / 3600,
		"active_connections":         st.activeCount(),
		"total_requests":             totalRequests,
		"total_prompt_tokens":        promptTokens,
		"total_cached_tokens":        cachedTokens,
		"total_input_tokens":         promptTokens - cachedTokens,
		"total_completion_tokens":    completionTokens,
		"total_tokens":               totalTokens,
		"cache_hit_pct":              cacheHitPct,
		"matching_total_requests":    totalRequests,
		"matching_total_tokens":      totalTokens,
		"lifetime_total_requests":    lifetimeRequests,
		"lifetime_prompt_tokens":     lifetimePromptTokens,
		"lifetime_cached_tokens":     lifetimeCachedTokens,
		"lifetime_input_tokens":      lifetimePromptTokens - lifetimeCachedTokens,
		"lifetime_completion_tokens": lifetimeCompletionTokens,
		"lifetime_total_tokens":      lifetimeTokens,
		"lifetime_cache_hit_pct":     lifetimeCacheHitPct(lifetimePromptTokens, lifetimeCachedTokens),
		"token_by_model":             st.tokenBreakdownByModel(model.RequestFilter{}),
		"total_request_bytes":        reqBytes,
		"total_response_bytes":       respBytes,
		"avg_prompt_ms":              avgPromptMs,
		"avg_completion_ms":          avgCompletionMs,
		"avg_total_ms":               avgTotalMs,
		"avg_first_byte_ms":          avgFirstByteMs,
		"requests_per_minute":        rpm,
		"prompt_tokens_per_second":   promptTokensPerSec,
		"decode_tokens_per_second":   decodeTokensPerSec,
		"tokens_per_second":          tokensPerSec,
		"errors_count":               errorsCount,
		"error_rate":                 errorRate,
		"streaming_requests":         streamCount,
	}, nil
}

// lifetimeCacheHitPct 计算全生命周期的缓存命中率（百分比）。
func lifetimeCacheHitPct(prompt, cached int64) float64 {
	if prompt <= 0 {
		return 0
	}
	return float64(cached) / float64(prompt) * 100
}

// tokenBreakdownByModel 按模型聚合 token 构成（输入/缓存/输出/命中率），只返回 token 总量前 10 的模型。
// 固定统计全生命周期（不受筛选窗口影响），与前端 Token 构成面板的“总”口径一致。
// 查询失败时返回空列表，不影响主统计返回。
func (st *Store) tokenBreakdownByModel(f model.RequestFilter) []map[string]any {
	query := `SELECT
		model,
		COALESCE(SUM(prompt_tokens),0),
		COALESCE(SUM(cached_prompt_tokens),0),
		COALESCE(SUM(completion_tokens),0)
		FROM requests
		WHERE model IS NOT NULL AND TRIM(model) != ''`
	args := []any{}
	query, args = appendRequestFilterSQL(query, args, f, st.isPostgres)
	query += ` GROUP BY model ORDER BY SUM(prompt_tokens) + SUM(completion_tokens) DESC LIMIT 10`

	rows, err := st.db.Raw(query, args...).Rows()
	if err != nil {
		return []map[string]any{} // 查询失败返回空列表，不影响主统计返回
	}
	defer func() { _ = rows.Close() }()

	out := make([]map[string]any, 0, 8)
	for rows.Next() {
		var modelName string
		var promptTok, cachedTok, completionTok int64
		if err := rows.Scan(&modelName, &promptTok, &cachedTok, &completionTok); err != nil {
			return []map[string]any{} // 同上：扫描失败返回空列表
		}
		hitPct := 0.0
		if promptTok > 0 {
			hitPct = float64(cachedTok) / float64(promptTok) * 100
		}
		out = append(out, map[string]any{
			"model":             modelName,
			"prompt_tokens":     promptTok,
			"cached_tokens":     cachedTok,
			"input_tokens":      promptTok - cachedTok,
			"completion_tokens": completionTok,
			"total_tokens":      promptTok + completionTok,
			"cache_hit_pct":     hitPct,
		})
	}
	if err := rows.Err(); err != nil {
		return []map[string]any{} // 同上：迭代错误返回空列表
	}
	return out
}
