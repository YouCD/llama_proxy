package store

// store_stats_trend.go 趋势聚合：按日（GetDailyStats）与按分钟（GetMinuteStats），均按 +8 时区分桶。

import (
	"fmt"
	"time"

	"llama_proxy/internal/model"
)

func (st *Store) GetDailyStats(days int, f model.RequestFilter) ([]map[string]any, error) {
	if days <= 0 {
		days = 30
	}
	if days > 365 {
		days = 365
	}

	// 存储层 created_at 为 UTC（Postgres 为 TIMESTAMPTZ，SQLite 为 UTC 墙壁时间）。
	// 按 +8 时区分组日期，使 08:00 UTC 之前的请求归属到本地日期，避免跨天错位。
	dateExpr := `date(created_at, '+8 hours')`
	if st.isPostgres {
		dateExpr = `to_char(created_at AT TIME ZONE 'Asia/Shanghai', 'YYYY-MM-DD')`
	}

	// 时间窗口：优先使用 filter 中的绝对时间，否则回退到"本地时区（+8）(days-1) 天前的零点"。
	loc := time.FixedZone("CST", 8*3600)
	localNow := time.Now().In(loc)
	if f.TimeFrom.IsZero() {
		localStart := time.Date(localNow.Year(), localNow.Month(), localNow.Day()-(days-1), 0, 0, 0, 0, loc)
		f.TimeFrom = localStart.UTC()
	}
	if f.TimeTo.IsZero() {
		f.TimeTo = time.Now().UTC()
	}

	query := `SELECT
		` + dateExpr + `,
		COUNT(*),
		COALESCE(SUM(prompt_tokens),0),
		COALESCE(SUM(cached_prompt_tokens),0),
		COALESCE(SUM(completion_tokens),0),
		COALESCE(SUM(total_tokens),0),
		COALESCE(SUM(CASE WHEN status_code = 200 THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN status_code >= 400 AND status_code < 500 THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN status_code >= 500 THEN 1 ELSE 0 END),0),
		COALESCE(AVG(first_byte_ms),0)
		FROM requests
		WHERE 1=1`
	args := []any{}
	query, args = appendRequestFilterSQL(query, args, f, st.isPostgres)
	query += `
		GROUP BY ` + dateExpr + `
		ORDER BY ` + dateExpr + ` ASC`

	rows, err := st.db.Raw(query, args...).Rows()
	if err != nil {
		return nil, fmt.Errorf("query daily stats: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]map[string]any, 0, days)
	for rows.Next() {
		var date string
		var count, promptTok, cachedTok, completionTok, totalTok, okCount, err4xx, err5xx int64
		var avgFirstByteMs float64
		if err := rows.Scan(&date, &count, &promptTok, &cachedTok, &completionTok, &totalTok,
			&okCount, &err4xx, &err5xx, &avgFirstByteMs); err != nil {
			return nil, fmt.Errorf("scan daily stats row: %w", err)
		}
		out = append(out, map[string]any{
			"date":                 date,
			"total_requests":       count,
			"prompt_tokens":        promptTok,
			"cached_prompt_tokens": cachedTok,
			"completion_tokens":    completionTok,
			"total_tokens":         totalTok,
			"ok_requests":          okCount,
			"err4xx":               err4xx,
			"err5xx":               err5xx,
			"avg_first_byte_ms":    avgFirstByteMs,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate daily stats: %w", err)
	}
	return out, nil
}

// GetMinuteStats 按分钟（+8 时区）聚合请求统计，窗口为最近 minutes 分钟。

func (st *Store) GetMinuteStats(minutes int, f model.RequestFilter) ([]map[string]any, error) {
	if minutes <= 0 {
		minutes = 60
	}
	if minutes > 1440 {
		minutes = 1440
	}

	// 与 GetDailyStats 同理：存储层为 UTC，按 +8 时区取分钟桶，避免跨时区错位。
	minuteExpr := `strftime('%Y-%m-%d %H:%M', created_at, '+8 hours')`
	if st.isPostgres {
		minuteExpr = `to_char(created_at AT TIME ZONE 'Asia/Shanghai', 'YYYY-MM-DD HH24:MI')`
	}

	// 窗口：[now 所在分钟 - (minutes-1) 分钟, now]，分钟对齐。
	loc := time.FixedZone("CST", 8*3600)
	end := time.Now().UTC().In(loc).Truncate(time.Minute)
	start := end.Add(-time.Duration(minutes-1) * time.Minute)
	if f.TimeFrom.IsZero() {
		f.TimeFrom = start.UTC()
	}
	if f.TimeTo.IsZero() {
		f.TimeTo = time.Now().UTC()
	}

	query := `SELECT
		` + minuteExpr + `,
		COUNT(*),
		COALESCE(SUM(prompt_tokens),0),
		COALESCE(SUM(cached_prompt_tokens),0),
		COALESCE(SUM(completion_tokens),0),
		COALESCE(SUM(total_tokens),0),
		COALESCE(AVG(first_byte_ms),0),
		COALESCE(SUM(CASE WHEN status_code = 200 THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN status_code >= 400 AND status_code < 500 THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN status_code >= 500 THEN 1 ELSE 0 END),0)
		FROM requests
		WHERE 1=1`
	args := []any{}
	query, args = appendRequestFilterSQL(query, args, f, st.isPostgres)
	query += ` GROUP BY ` + minuteExpr + ` ORDER BY ` + minuteExpr + ` ASC`

	rows, err := st.db.Raw(query, args...).Rows()
	if err != nil {
		return nil, fmt.Errorf("query minute stats: %w", err)
	}
	defer func() { _ = rows.Close() }()

	buckets := make(map[string][]any, minutes)
	for rows.Next() {
		var minute string
		var count, promptTok, cachedTok, completionTok, totalTok, okCount, err4xx, err5xx int64
		var avgFirstByteMs float64
		if err := rows.Scan(&minute, &count, &promptTok, &cachedTok, &completionTok,
			&totalTok, &avgFirstByteMs, &okCount, &err4xx, &err5xx); err != nil {
			return nil, fmt.Errorf("scan minute stats row: %w", err)
		}
		buckets[minute] = []any{count, promptTok, cachedTok, completionTok, totalTok, avgFirstByteMs, okCount, err4xx, err5xx}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate minute stats: %w", err)
	}

	// 补零：窗口内每个分钟桶都要有一行，无数据的分钟输出 0。
	out := make([]map[string]any, 0, minutes)
	for i := range minutes {
		key := start.Add(time.Duration(i) * time.Minute).Format("2006-01-02 15:04")
		vals, ok := buckets[key]
		if !ok {
			vals = []any{int64(0), int64(0), int64(0), int64(0), int64(0), float64(0), int64(0), int64(0), int64(0)}
		}
		out = append(out, map[string]any{
			"minute":               key,
			"total_requests":       vals[0],
			"prompt_tokens":        vals[1],
			"cached_prompt_tokens": vals[2],
			"completion_tokens":    vals[3],
			"total_tokens":         vals[4],
			"avg_first_byte_ms":    vals[5],
			"ok_requests":          vals[6],
			"err4xx":               vals[7],
			"err5xx":               vals[8],
		})
	}
	return out, nil
}
