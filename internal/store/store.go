// Package store 封装请求持久化、原始报文存储与统计查询。
package store

import (
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"llama_proxy/internal/db"
	"llama_proxy/internal/model"
)

type Store struct {
	db      db.Database
	dataDir string
	// retentionDays 数据保留天数，atomic 支持配置热更新（SetRetentionDays）。
	retentionDays atomic.Int64
	// cleanupDBRecords 定时清理时是否删除数据库历史记录；默认 false（永久保留，只清 raw/）。
	cleanupDBRecords atomic.Bool
	isPostgres       bool

	// Active 返回当前在途请求数（用于统计的 active_connections）；nil 按 0 计。
	Active func() int64
}

// New 基于数据库句柄与数据目录创建 Store。
func New(database db.Database, dataDir string, retentionDays int) *Store {
	st := &Store{
		db:         database,
		dataDir:    dataDir,
		isPostgres: db.IsPostgresDB(database),
	}
	st.retentionDays.Store(int64(retentionDays))
	return st
}

// SetRetentionDays 热更新数据保留天数（Cleanup 下一次执行时生效）。
func (st *Store) SetRetentionDays(days int) {
	st.retentionDays.Store(int64(days))
}

// SetCleanupDBRecords 热更新是否删除数据库历史记录（Cleanup 下一次执行时生效）。
func (st *Store) SetCleanupDBRecords(enabled bool) {
	st.cleanupDBRecords.Store(enabled)
}

// likeEscapeChar 是 LIKE 通配符转义字符，需与各 LIKE 子句的 ESCAPE '\\' 保持一致。
const likeEscapeChar = '\\'

// escapeLikeValue 转义用户输入中的 LIKE 元字符（%、_ 与转义符本身），
// 使其按字面量匹配，避免输入 "%" / "_" 时退化成全表通配。
func escapeLikeValue(v string) string {
	if !strings.ContainsAny(v, `%_\`) {
		return v
	}
	var b strings.Builder
	b.Grow(len(v))
	for i := range len(v) {
		if v[i] == '%' || v[i] == '_' || v[i] == likeEscapeChar {
			b.WriteByte(likeEscapeChar)
		}
		b.WriteByte(v[i])
	}
	return b.String()
}

// likePattern 构造两端带通配符的 LIKE 匹配串（内部字面量已转义）。
func likePattern(v string) string {
	return "%" + escapeLikeValue(v) + "%"
}

func filterTimeArg(t time.Time, isPostgres bool) any {
	if isPostgres {
		return t.UTC()
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// EffectiveWindow 返回筛选生效的 [from, to] 时间窗口。
// 若 filter 指定了绝对时间（TimeFrom/TimeTo）则优先使用，否则回退到“最近 fallbackHours 小时”。
func (st *Store) EffectiveWindow(f model.RequestFilter, fallbackHours int) (time.Time, time.Time) {
	now := time.Now().UTC()
	from := now.Add(-time.Duration(fallbackHours) * time.Hour)
	to := now
	if !f.TimeFrom.IsZero() {
		from = f.TimeFrom.UTC()
	}
	if !f.TimeTo.IsZero() {
		to = f.TimeTo.UTC()
	}
	return from, to
}

func appendRequestFilterSQL(query string, args []any, f model.RequestFilter, isPostgres bool) (string, []any) {
	if f.ChatCompletionsOnly {
		query += ` AND method = ? AND path = ?`
		args = append(args, http.MethodPost, "/v1/chat/completions")
	}
	if f.Path != "" {
		query += ` AND path LIKE ? ESCAPE '\'`
		args = append(args, likePattern(f.Path))
	}
	if f.Model != "" {
		query += ` AND model LIKE ? ESCAPE '\'`
		args = append(args, likePattern(f.Model))
	}
	if f.Method != "" {
		query += ` AND method = ?`
		args = append(args, f.Method)
	}
	if f.Backend != "" {
		query += ` AND backend_url = ?`
		args = append(args, f.Backend)
	}
	if f.ClientIP != "" {
		query += ` AND client_ip LIKE ? ESCAPE '\'`
		args = append(args, likePattern(f.ClientIP))
	}
	if f.UserAgent != "" {
		query += ` AND user_agent LIKE ? ESCAPE '\'`
		args = append(args, likePattern(f.UserAgent))
	}
	if f.StatusCode > 0 {
		query += ` AND status_code = ?`
		args = append(args, f.StatusCode)
	}
	switch f.StatusClass {
	case "4xx":
		query += ` AND status_code >= 400 AND status_code < 500`
	case "5xx":
		query += ` AND status_code >= 500`
	}
	if !f.TimeFrom.IsZero() {
		query += ` AND created_at >= ?`
		args = append(args, filterTimeArg(f.TimeFrom, isPostgres))
	}
	if !f.TimeTo.IsZero() {
		query += ` AND created_at <= ?`
		args = append(args, filterTimeArg(f.TimeTo, isPostgres))
	}
	if f.Streaming != nil {
		query += ` AND is_streaming = ?`
		args = append(args, *f.Streaming)
	}
	if f.ErrorsOnly {
		query += ` AND (status_code >= 400 OR error_text != '')`
	}
	if f.WithTokens {
		query += ` AND total_tokens > 0`
	}
	if f.Search != "" {
		query += ` AND (
			id LIKE ? ESCAPE '\' OR path LIKE ? ESCAPE '\' OR query LIKE ? ESCAPE '\'
			OR client_ip LIKE ? ESCAPE '\' OR model LIKE ? ESCAPE '\' OR error_text LIKE ? ESCAPE '\'
		)`
		pattern := likePattern(f.Search)
		args = append(args, pattern, pattern, pattern, pattern, pattern, pattern)
	}
	return query, args
}

// DataDir 返回原始报文存储目录。
func (st *Store) DataDir() string { return st.dataDir }

// activeCount 返回在途请求数（Active 未注入时按 0 计）。
func (st *Store) activeCount() int64 {
	if st.Active != nil {
		return st.Active()
	}
	return 0
}

// createdAtValue 将时间转换为数据库参数（PostgreSQL 用 time.Time，SQLite 用 RFC3339Nano 字符串）。
func (st *Store) createdAtValue(t time.Time) any {
	if st.isPostgres {
		return t.UTC()
	}
	return t.UTC().Format(time.RFC3339Nano)
}
