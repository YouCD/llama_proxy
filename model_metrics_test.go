package main

import (
	"testing"

	"llama_proxy/internal/meta"
)

func TestDeriveLlamaCpp(t *testing.T) {
	text := `# HELP llamacpp:prompt_tokens_total prompt
llamacpp:prompt_tokens_total 8952
llamacpp:prompt_tokens_cached_total 107489
llamacpp:prompt_seconds_total 7.49315
llamacpp:tokens_predicted_total 3543
llamacpp:tokens_predicted_seconds_total 38.968
llamacpp:n_decode_total 1512
llamacpp:n_tokens_max 12481
llamacpp:spec_decode_num_draft_tokens_total 4422
llamacpp:spec_decode_num_accepted_tokens_total 2052
llamacpp:spec_decode_num_drafts_total 1474
llamacpp:requests_processing 0
llamacpp:requests_deferred 0
llamacpp:spec_decode_num_accepted_tokens_per_pos_total{position="0"} 1242
`
	m := meta.ParsePrometheusText(text)
	if got := detectMetricsBackend(m); got != "llamacpp" {
		t.Fatalf("backend=%q", got)
	}
	d := deriveLlamaCpp(m)
	assertClose(t, d, "cache_hit_pct", 107489.0/(107489.0+8952.0)*100)
	assertClose(t, d, "decode_tok_per_sec", 3543.0/38.968)
	assertClose(t, d, "prompt_tok_per_sec", 8952.0/7.49315)
	assertClose(t, d, "spec_accept_pct", 2052.0/4422.0*100)
	assertClose(t, d, "avg_draft_len", 4422.0/1474.0)
	assertClose(t, d, "accepted_per_round", 2052.0/1474.0)
	if d["max_seq_len"] != 12481.0 {
		t.Fatalf("max_seq_len=%v", d["max_seq_len"])
	}
	// requests_processing/deferred 为 0：省略不展示
	if _, ok := d["running_requests"]; ok {
		t.Fatal("running_requests should be omitted when 0")
	}
}

func TestDeriveVllm(t *testing.T) {
	text := `# HELP vllm metrics
vllm:prompt_tokens_total{model_name="m"} 1000
vllm:generation_tokens_total{model_name="m"} 2000
vllm:prefix_cache_queries_total{model_name="m"} 500
vllm:prefix_cache_hits_total{model_name="m"} 300
vllm:time_per_output_token_seconds_sum{model_name="m"} 40
vllm:time_per_output_token_seconds_count{model_name="m"} 2000
vllm:time_to_first_token_seconds_sum{model_name="m"} 5
vllm:time_to_first_token_seconds_count{model_name="m"} 10
vllm:gpu_cache_usage_perc{model_name="m"} 0.35
vllm:num_requests_running{model_name="m"} 2
vllm:num_requests_waiting{model_name="m"} 1
vllm:spec_decode_num_draft_tokens_total{model_name="m"} 400
vllm:spec_decode_num_accept_tokens_total{model_name="m"} 180
vllm:spec_decode_num_drafts_total{model_name="m"} 100
`
	m := meta.ParsePrometheusText(text)
	if got := detectMetricsBackend(m); got != "vllm" {
		t.Fatalf("backend=%q", got)
	}
	d := deriveVllm(m)
	// 标签聚合：model_name 标签去除后求和
	assertClose(t, d, "prompt_tokens", 1000)
	assertClose(t, d, "cache_hit_pct", 60)
	assertClose(t, d, "decode_tok_per_sec", 50) // count/sum = 2000/40
	assertClose(t, d, "ttft_ms", 500)           // 5/10*1000
	assertClose(t, d, "kv_cache_usage_pct", 35)
	assertClose(t, d, "spec_accept_pct", 45) // 180/400
	assertClose(t, d, "accepted_per_round", 1.8)
	assertClose(t, d, "avg_draft_len", 4)
	if d["running_requests"] != float64(2) || d["queued_requests"] != float64(1) {
		t.Fatalf("running=%v queued=%v", d["running_requests"], d["queued_requests"])
	}
}

func TestDetectUnknownBackend(t *testing.T) {
	m := meta.ParsePrometheusText("some_metric 1\n")
	if got := detectMetricsBackend(m); got != "unknown" {
		t.Fatalf("backend=%q", got)
	}
	if d := deriveMetrics("unknown", m); len(d) != 0 {
		t.Fatalf("unknown backend should derive nothing, got %v", d)
	}
}

func assertClose(t *testing.T, d map[string]any, key string, want float64) {
	t.Helper()
	v, ok := d[key]
	if !ok {
		t.Fatalf("key %q missing in %v", key, d)
	}
	f, ok := v.(float64)
	if !ok {
		t.Fatalf("key %q not float64: %T", key, v)
	}
	diff := f - want
	if diff < 0 {
		diff = -diff
	}
	if want == 0 {
		if diff > 1e-9 {
			t.Fatalf("key %q = %v, want %v", key, f, want)
		}
		return
	}
	if diff/want > 1e-6 {
		t.Fatalf("key %q = %v, want %v", key, f, want)
	}
}
