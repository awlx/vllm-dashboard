package vllm

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestDiscoverServedModelName(t *testing.T) {
	for _, testcase := range []struct{ body, want string }{
		{`{"data":[{"id":"actual-served-model"}]}`, "actual-served-model"},
		{`{"data":[{"id":"first"},{"id":"second"}]}`, ""},
		{`<html>not an API</html>`, ""},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/prefix/v1/models" {
				t.Errorf("wrong discovery path: %s", r.URL.Path)
			}
			_, _ = w.Write([]byte(testcase.body))
		}))
		got := ServedModelName(server.URL + "/prefix/metrics")
		server.Close()
		if got != testcase.want {
			t.Fatalf("discovered %q, want %q", got, testcase.want)
		}
	}
}

func TestScrapeVLLMUsesTensorFoldLiveGenerationTokens(t *testing.T) {
	healthBody := `{"ok": true, "backend": "tensorfold", "completion_tokens_total": 1250}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics":
			_, _ = w.Write([]byte("tensorfold:generation_tokens_total 1000\nvllm:generation_tokens_total{model_name=\"m\"} 1000\n"))
		case "/health":
			_, _ = w.Write([]byte(healthBody))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	metrics, _, err := Scrape(server.URL + "/metrics")
	if err != nil || metrics["vllm:generation_tokens_total"] != 1250 {
		t.Fatalf("live tokens not used: %v %v", metrics, err)
	}
	if _, ok := metrics["vllm:prefix_cache_queries_total"]; ok {
		t.Fatalf("prefix cache derived without health counters: %v", metrics)
	}
	healthBody = `{"ok": true, "completion_tokens_total": 1250, "prompt_tokens_total": 4000, "cached_tokens_total": 3000}`
	metrics, _, err = Scrape(server.URL + "/metrics")
	if err != nil || metrics["vllm:prefix_cache_queries_total"] != 4000 || metrics["vllm:prefix_cache_hits_total"] != 3000 {
		t.Fatalf("prefix cache not derived from health: %v %v", metrics, err)
	}
	healthBody = `{"ok": true}`
	if _, _, err := Scrape(server.URL + "/metrics"); err == nil {
		t.Fatal("accepted TensorFold health without live counter")
	}
}

func TestScrapeVLLMUsesNativeTensorFoldMetrics(t *testing.T) {
	body := `tensorfold:prompt_tokens_total 4000
tensorfold:generation_tokens_total 1000
tensorfold:generation_tokens_running{slot="0"} 25
tensorfold:generation_tokens_running{slot="1"} 5
tensorfold:requests_running 2
tensorfold:num_requests_running 2
tensorfold:num_requests_waiting 1
tensorfold:kv_cache_usage_perc{stream="0"} 0.25
tensorfold:kv_cache_usage_perc{stream="1"} 0.75
tensorfold:kv_cache_usage_perc{stream="2"} 0.5
tensorfold:prefix_cache_queries_total 4000
tensorfold:prefix_cache_hits_total 3200
tensorfold:prompt_cache_bytes 2147483648
tensorfold:prompt_cache_states 3
tensorfold:prompt_cache_evictions_total 4
tensorfold:disk_cache_evictions_total 0
tensorfold:disk_cache_held_bytes 128
tensorfold:disk_cache_capacity_bytes 256
tensorfold:disk_cache_written_bytes_total 320
tensorfold:disk_cache_read_bytes_total 42
tensorfold:prompt_cache_lookups_total{reason="cold"} 98
tensorfold:prompt_cache_lookups_total{reason="evicted"} 2
tensorfold:prompt_cache_lost_tokens_total{reason="evicted"} 0
tensorfold:prompt_cache_lost_tokens_total{reason="expired"} 900
tensorfold:prompt_tokens_cached_total 3200
tensorfold:request_prefill_seconds_sum 1.25
tensorfold:spec_decode_num_draft_tokens_total 60
tensorfold:spec_decode_num_accepted_tokens_total 42
tensorfold:e2e_request_latency_seconds_sum 6
tensorfold:e2e_request_latency_seconds_count 3
tensorfold:time_to_first_token_seconds_sum 0.6
tensorfold:time_to_first_token_seconds_count 3
tensorfold:request_time_per_output_token_seconds_sum 0.12
tensorfold:request_time_per_output_token_seconds_count 3
tensorfold:preemptions_total 1
`
	healthCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			healthCalls++
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	want := map[string]float64{
		"vllm:prompt_tokens_total":                          4000,
		"vllm:generation_tokens_total":                      1030,
		"vllm:num_requests_running":                         2,
		"vllm:num_requests_waiting":                         1,
		"vllm:kv_cache_usage_perc":                          0.75,
		"vllm:prefix_cache_queries_total":                   4000,
		"vllm:prefix_cache_hits_total":                      3200,
		"tensorfold:prompt_cache_bytes":                     2147483648,
		"tensorfold:prompt_cache_states":                    3,
		"tensorfold:prompt_cache_evictions":                 4,
		"tensorfold:disk_evictions":                         0,
		"tensorfold:disk_held_bytes":                        128,
		"tensorfold:disk_cap_bytes":                         256,
		"tensorfold:disk_written_bytes":                     320,
		"tensorfold:disk_read_bytes":                        42,
		"tensorfold:prompt_cache_lookups_total:evicted":     2,
		"tensorfold:prompt_cache_lost_tokens_total:evicted": 0,
		"tensorfold:prompt_tokens_cached_total":             3200,
		"tensorfold:request_prefill_seconds_sum":            1.25,
		"vllm:spec_decode_num_draft_tokens_total":           60,
		"vllm:spec_decode_num_accepted_tokens_total":        42,
		"vllm:e2e_request_latency_seconds_sum":              6,
		"vllm:e2e_request_latency_seconds_count":            3,
		"vllm:request_success_total":                        3,
		"vllm:time_to_first_token_seconds_sum":              0.6,
		"vllm:time_to_first_token_seconds_count":            3,
		"vllm:inter_token_latency_seconds_sum":              0.12,
		"vllm:inter_token_latency_seconds_count":            3,
		"vllm:num_preemptions_total":                        1,
	}
	metrics, _, err := Scrape(server.URL + "/metrics")
	if err != nil || !reflect.DeepEqual(metrics, want) || healthCalls != 0 {
		t.Fatalf("native TensorFold metrics not normalized: %v %v health=%d", metrics, err, healthCalls)
	}
	body = strings.Replace(body, "generation_tokens_total 1000", "generation_tokens_total 1030", 1)
	body = strings.Replace(body, `generation_tokens_running{slot="0"} 25`, `generation_tokens_running{slot="0"} 0`, 1)
	body = strings.Replace(body, `generation_tokens_running{slot="1"} 5`, `generation_tokens_running{slot="1"} 0`, 1)
	metrics, _, err = Scrape(server.URL + "/metrics")
	if err != nil || metrics["vllm:generation_tokens_total"] != 1030 {
		t.Fatalf("finished stream double-counted: %v %v", metrics, err)
	}
}

func TestTensorFoldStatsOptional(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/model/stats" {
			http.Error(w, "disabled", http.StatusForbidden)
			return
		}
		io.WriteString(w, `{"prompt_cache":{"evicted":4,"entries":[{"id":"private"}]},"disk":{"evicted":0,"held_bytes":128,"cap_bytes":512}}`)
	}))
	defer server.Close()
	m := map[string]float64{"vllm:prompt_tokens_total": 80}
	if err := AddTensorFoldStats(server.URL+"/metrics", m); err == nil || len(m) != 1 {
		t.Fatal("denied stats changed the scrape or returned success")
	}
	if err := AddTensorFoldStats(server.URL+"/model/metrics", m); err != nil {
		t.Fatal(err)
	}
	want := map[string]float64{"vllm:prompt_tokens_total": 80, "tensorfold:prompt_cache_evictions": 4, "tensorfold:disk_evictions": 0, "tensorfold:disk_held_bytes": 128, "tensorfold:disk_cap_bytes": 512}
	if !reflect.DeepEqual(m, want) {
		t.Fatalf("wrong aggregate fields: %v", m)
	}
}

func TestScrapeVLLMRejectsInvalidNativeTensorFoldMetrics(t *testing.T) {
	for _, body := range []string{
		"tensorfold:unknown 1\n",
		"tensorfold:generation_tokens_total 1\n",
		"tensorfold:prompt_tokens_total 10\ntensorfold:generation_tokens_total NaN\ntensorfold:generation_tokens_running 0\n",
		"tensorfold:prompt_tokens_total 10\ntensorfold:generation_tokens_total -1\ntensorfold:generation_tokens_running 0\n",
		"tensorfold:prompt_tokens_total 10\ntensorfold:generation_tokens_total 1e308\ntensorfold:generation_tokens_running 1e308\n",
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		_, _, err := Scrape(server.URL + "/metrics")
		server.Close()
		if err == nil {
			t.Fatalf("accepted invalid native TensorFold metrics %q", body)
		}
	}
}

func TestScrapeVLLMIgnoresHealthForVLLM(t *testing.T) {
	healthCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			healthCalls++
			return
		}
		_, _ = w.Write([]byte("vllm:generation_tokens_total{model_name=\"m\"} 42\n"))
	}))
	defer server.Close()

	metrics, _, err := Scrape(server.URL + "/metrics")
	if err != nil || metrics["vllm:generation_tokens_total"] != 42 || healthCalls != 0 {
		t.Fatalf("vLLM scrape changed: %v %v health=%d", metrics, err, healthCalls)
	}
}

func TestScrapeVLLMRejectsErrorAndNonMetrics(t *testing.T) {
	for _, body := range []string{"server error", "<html>not metrics</html>", "other_metric 1\n"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if body == "server error" {
				w.WriteHeader(503)
			}
			_, _ = w.Write([]byte(body))
		}))
		_, _, err := Scrape(server.URL)
		server.Close()
		if err == nil {
			t.Fatalf("accepted invalid engine response %q", body)
		}
	}
}

func TestScrapeSkipsBucketsAndOtherSeries(t *testing.T) {
	body := "# HELP vllm:e2e_request_latency_seconds x\n" +
		"vllm:e2e_request_latency_seconds_bucket{le=\"1.0\"} 5\n" +
		"vllm:e2e_request_latency_seconds_bucket{le=\"+Inf\"} 9\n" +
		"vllm:e2e_request_latency_seconds_sum 4.5\n" +
		"vllm:e2e_request_latency_seconds_count 9\n" +
		"process_cpu_seconds_total 12\n" +
		"vllm:num_requests_running{model_name=\"m\"} 2\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()
	metrics, _, err := Scrape(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]float64{
		"vllm:e2e_request_latency_seconds_sum":   4.5,
		"vllm:e2e_request_latency_seconds_count": 9,
		"vllm:num_requests_running":              2,
	}
	if len(metrics) != len(want) {
		t.Fatalf("got %v, want %v", metrics, want)
	}
	for name, value := range want {
		if metrics[name] != value {
			t.Fatalf("%s = %v, want %v", name, metrics[name], value)
		}
	}
}

func TestScrapeVLLMReadsCacheConfigLabels(t *testing.T) {
	// The info gauges carry the KV-cache configuration as labels; their
	// value is always 1 and must not reach the numeric series. The escaped
	// quote in model_name checks the label unquoting.
	body := "# HELP vllm:cache_config_info Config info.\n" +
		"# TYPE vllm:cache_config_info gauge\n" +
		"vllm:cache_config_info{model_name=\"Qwen/Qwen3\\\"-27B\",kv_cache_size_tokens=\"1478492\",num_gpu_blocks=\"1128\",block_size=\"1600\",gpu_memory_utilization=\"None\",cache_dtype=\"fp8\"} 1.0\n" +
		"vllm:kv_offload_config_info{cpu_kv_cache_size_bytes=\"68719476736\"} 1.0\n" +
		"vllm:num_requests_running 2\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()

	metrics, cache, err := Scrape(server.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	if len(metrics) != 1 || metrics["vllm:num_requests_running"] != 2 {
		t.Fatalf("info gauges leaked into the numeric series: %v", metrics)
	}
	if cache.KVCacheTokens != 1478492 || cache.NumGPUBlocks != 1128 || cache.BlockSize != 1600 {
		t.Fatalf("cache tokens not read: %+v", cache)
	}
	if cache.CacheDtype != "fp8" {
		t.Fatalf("cache dtype = %q, want fp8", cache.CacheDtype)
	}
	if cache.MemUtilFrac != 0 {
		t.Fatalf("gpu_memory_utilization=None read as %v, want 0", cache.MemUtilFrac)
	}
	if cache.OffloadGB != 64 {
		t.Fatalf("offload = %v GiB, want 64", cache.OffloadGB)
	}
}

func TestScrapeVLLMCacheConfigFallbacks(t *testing.T) {
	for _, testcase := range []struct {
		name        string
		body        string
		wantTokens  float64
		wantMemFrac float64
		wantOffload float64
	}{
		{
			// Older vLLM versions export no kv_cache_size_tokens label; the
			// block count times the block size is the capacity.
			name:        "blocks times block size",
			body:        "vllm:cache_config_info{num_gpu_blocks=\"2183\",block_size=\"2176\"} 1\nvllm:num_requests_running 0\n",
			wantTokens:  2183 * 2176,
			wantMemFrac: 0,
			wantOffload: 0,
		},
		{
			name:        "memory budget and offload size labels",
			body:        "vllm:cache_config_info{kv_cache_size_tokens=\"1000000\",gpu_memory_utilization=\"0.75\",kv_offloading_size=\"128.0\"} 1\nvllm:num_requests_running 0\n",
			wantTokens:  1000000,
			wantMemFrac: 0.75,
			wantOffload: 128,
		},
		{
			// A budget above 100 % is a misconfiguration, not a fraction.
			name:        "implausible budget ignored",
			body:        "vllm:cache_config_info{kv_cache_size_tokens=\"1000000\",gpu_memory_utilization=\"1.5\"} 1\nvllm:num_requests_running 0\n",
			wantTokens:  1000000,
			wantMemFrac: 0,
			wantOffload: 0,
		},
	} {
		t.Run(testcase.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, testcase.body)
			}))
			defer server.Close()
			_, cache, err := Scrape(server.URL + "/metrics")
			if err != nil {
				t.Fatal(err)
			}
			if cache.KVCacheTokens != testcase.wantTokens || cache.MemUtilFrac != testcase.wantMemFrac || cache.OffloadGB != testcase.wantOffload {
				t.Fatalf("cache = %+v, want tokens=%v frac=%v offload=%v", cache, testcase.wantTokens, testcase.wantMemFrac, testcase.wantOffload)
			}
		})
	}
}

func TestScrapeVLLMWithoutCacheConfigStaysEmpty(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "vllm:num_requests_running 1\n")
	}))
	defer server.Close()
	_, cache, err := Scrape(server.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	if cache != (CacheConfig{}) {
		t.Fatalf("cache config not empty: %+v", cache)
	}
}
