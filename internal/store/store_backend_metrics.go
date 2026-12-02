package store

import (
	"fmt"
	"time"

	"llama_proxy/internal/db"
)

func (st *Store) GetBackendMetrics(limit int) ([]map[string]any, error) {
	if limit <= 0 || limit > 5000 {
		limit = 200
	}
	rows, err := st.db.Raw(`SELECT created_at, backend_url, metric_name, metric_value
		FROM backend_metrics ORDER BY created_at DESC, id DESC LIMIT ?`, limit).Rows()
	if err != nil {
		return nil, fmt.Errorf("query backend metrics: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]map[string]any, 0, limit)
	for rows.Next() {
		var createdAt string
		var backendURL string
		var metricName string
		var metricValue float64
		if err := rows.Scan(&createdAt, &backendURL, &metricName, &metricValue); err != nil {
			return nil, fmt.Errorf("scan backend metrics row: %w", err)
		}
		out = append(out, map[string]any{
			"created_at":   createdAt,
			"backend_url":  backendURL,
			"metric_name":  metricName,
			"metric_value": metricValue,
		})
	}
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("scan backend metrics: %w", err)
	}
	return out, nil
}

func (st *Store) RecordBackendMetrics(baseURL string, metrics map[string]float64) error {
	if len(metrics) == 0 {
		return nil
	}
	now := st.createdAtValue(time.Now().UTC())
	err := db.RetryWrite(func() error {
		tx := st.db.Begin()
		if tx.Error != nil {
			return fmt.Errorf("begin backend metrics tx: %w", tx.Error)
		}
		for name, value := range metrics {
			if err := tx.Exec(`INSERT INTO backend_metrics (created_at, backend_url, metric_name, metric_value) VALUES (?, ?, ?, ?)`, now, baseURL, name, value).Error; err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("insert backend metric %s: %w", name, err)
			}
		}
		if err := tx.Commit().Error; err != nil {
			return fmt.Errorf("commit backend metrics tx: %w", err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("record backend metrics for %s: %w", baseURL, err)
	}
	return nil
}

// DataDir 返回原始报文与本地数据目录。
