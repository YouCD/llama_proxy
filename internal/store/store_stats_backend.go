package store

// store_stats_backend.go 按后端的统计与筛选下拉框所需的去重值查询（模型/后端/路径/IP/UA）。

import (
	"fmt"
	"sort"
	"strings"

	"llama_proxy/internal/db"
	"llama_proxy/internal/model"
)

func (st *Store) GetModels() ([]string, error) {
	var query string
	if st.isPostgres {
		query = `SELECT DISTINCT model FROM (
			SELECT model FROM requests WHERE model IS NOT NULL AND TRIM(model) != ''
			ORDER BY lower(model) ASC
		) t`
	} else {
		query = `SELECT DISTINCT model
		FROM requests
		WHERE model IS NOT NULL AND TRIM(model) != ''
		ORDER BY model COLLATE NOCASE ASC`
	}
	return scanDistinctStrings(st.db, query, 64)
}

// scanDistinctStrings 执行单列查询并返回去除空白后的非空字符串列表。
func scanDistinctStrings(database db.Database, query string, hint int) ([]string, error) {
	var raw []string
	if err := database.Raw(query).Scan(&raw).Error; err != nil {
		return nil, err
	}
	items := make([]string, 0, hint)
	for _, v := range raw {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		items = append(items, v)
	}
	return items, nil
}

func (st *Store) GetStatsByBackend(f model.RequestFilter) ([]map[string]any, error) {
	from := f.TimeFrom.UTC()
	to := f.TimeTo.UTC()

	streamSumSQL := `COALESCE(SUM(is_streaming),0)`
	if st.isPostgres {
		streamSumSQL = `COALESCE(SUM(CASE WHEN is_streaming THEN 1 ELSE 0 END),0)`
	}

	query := `SELECT
		backend_url,
		COUNT(*),
		COALESCE(SUM(prompt_tokens),0),
		COALESCE(SUM(cached_prompt_tokens),0),
		COALESCE(SUM(completion_tokens),0),
		COALESCE(SUM(total_tokens),0),
		COALESCE(AVG(total_ms),0),
		COALESCE(AVG(first_byte_ms),0),
		COALESCE(SUM(CASE WHEN status_code >= 400 OR error_text != '' THEN 1 ELSE 0 END),0),
		` + streamSumSQL + `
		FROM requests
		WHERE created_at >= ? AND created_at <= ? AND backend_url IS NOT NULL AND TRIM(backend_url) != ''
		GROUP BY backend_url
		ORDER BY COUNT(*) DESC`

	rows, err := st.db.Raw(query, filterTimeArg(from, st.isPostgres), filterTimeArg(to, st.isPostgres)).Rows()
	if err != nil {
		return nil, fmt.Errorf("query backend stats: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]map[string]any, 0, 16)
	for rows.Next() {
		var backend string
		var count int64
		var promptTokens int64
		var cachedTokens int64
		var completionTokens int64
		var totalTokens int64
		var avgTotalMs float64
		var avgFirstByteMs float64
		var errorsCount int64
		var streamCount int64
		if err := rows.Scan(&backend, &count, &promptTokens, &cachedTokens, &completionTokens, &totalTokens,
			&avgTotalMs, &avgFirstByteMs, &errorsCount, &streamCount); err != nil {
			return nil, fmt.Errorf("scan backend stats row: %w", err)
		}
		errorRate := 0.0
		if count > 0 {
			errorRate = float64(errorsCount) / float64(count)
		}
		out = append(out, map[string]any{
			"backend_url":          backend,
			"requests":             count,
			"prompt_tokens":        promptTokens,
			"cached_prompt_tokens": cachedTokens,
			"completion_tokens":    completionTokens,
			"total_tokens":         totalTokens,
			"avg_total_ms":         avgTotalMs,
			"avg_first_byte_ms":    avgFirstByteMs,
			"errors_count":         errorsCount,
			"error_rate":           errorRate,
			"streaming_requests":   streamCount,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate backend stats: %w", err)
	}
	return out, nil
}

// GetBackendTopModels 返回时间窗口内每个后端按请求数降序的前 maxPerBackend 个模型 ID。
// 用于面板在后端地址下方展示实际承载的模型（配置未登记 model 的后端也能显示）。
func (st *Store) GetBackendTopModels(f model.RequestFilter, maxPerBackend int) (map[string][]string, error) {
	from := f.TimeFrom.UTC()
	to := f.TimeTo.UTC()

	query := `SELECT backend_url, model, COUNT(*)
		FROM requests
		WHERE created_at >= ? AND created_at <= ?
			AND backend_url IS NOT NULL AND TRIM(backend_url) != ''
			AND model IS NOT NULL AND TRIM(model) != ''
		GROUP BY backend_url, model`

	rows, err := st.db.Raw(query, filterTimeArg(from, st.isPostgres), filterTimeArg(to, st.isPostgres)).Rows()
	if err != nil {
		return nil, fmt.Errorf("query backend top models: %w", err)
	}
	defer func() { _ = rows.Close() }()

	type entry struct {
		model string
		count int64
	}
	byBackend := make(map[string][]entry)
	var order []string
	for rows.Next() {
		var backend, m string
		var count int64
		if err := rows.Scan(&backend, &m, &count); err != nil {
			return nil, fmt.Errorf("scan backend top models row: %w", err)
		}
		if _, ok := byBackend[backend]; !ok {
			order = append(order, backend)
		}
		byBackend[backend] = append(byBackend[backend], entry{model: m, count: count})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate backend top models: %w", err)
	}

	out := make(map[string][]string, len(byBackend))
	for _, backend := range order {
		list := byBackend[backend]
		sort.SliceStable(list, func(i, j int) bool { return list[i].count > list[j].count })
		if len(list) > maxPerBackend {
			list = list[:maxPerBackend]
		}
		models := make([]string, 0, len(list))
		for _, e := range list {
			models = append(models, e.model)
		}
		out[backend] = models
	}
	return out, nil
}

func (st *Store) GetBackends() ([]string, error) {
	return scanDistinctStrings(st.db, `SELECT DISTINCT backend_url
		FROM requests
		WHERE backend_url IS NOT NULL AND TRIM(backend_url) != ''
		ORDER BY backend_url ASC`, 16)
}

func (st *Store) GetPaths() ([]string, error) {
	return scanDistinctStrings(st.db, `SELECT DISTINCT path
		FROM requests
		WHERE path IS NOT NULL AND TRIM(path) != ''
		ORDER BY path ASC`, 16)
}

func (st *Store) GetClientIPs() ([]string, error) {
	return scanDistinctStrings(st.db, `SELECT DISTINCT client_ip
		FROM requests
		WHERE client_ip IS NOT NULL AND TRIM(client_ip) != ''
		ORDER BY client_ip ASC`, 64)
}

func (st *Store) GetUserAgents() ([]string, error) {
	return scanDistinctStrings(st.db, `SELECT DISTINCT user_agent
		FROM requests
		WHERE user_agent IS NOT NULL AND TRIM(user_agent) != ''
		ORDER BY user_agent ASC`, 64)
}
