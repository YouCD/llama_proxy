package main

import (
	"testing"
)

// TestRecordURLFor unix 后端在数据库/面板中记为 http://127.0.0.1，其余原样。
func TestRecordURLFor(t *testing.T) {
	cases := []struct{ in, want string }{
		{"unix:///run/llama/qwen.sock", "http://127.0.0.1"},
		{"unix://rel/path.sock", "http://127.0.0.1"},
		{"http://127.0.0.1:8080/v1", "http://127.0.0.1:8080/v1"},
		{"https://api.example.com/v1", "https://api.example.com/v1"},
	}
	for _, tc := range cases {
		if got := recordURLFor(tc.in); got != tc.want {
			t.Errorf("recordURLFor(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
