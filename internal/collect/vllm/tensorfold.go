package vllm

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
)

func normalizeTensorFoldMetrics(raw map[string]float64) (map[string]float64, error) {
	for _, name := range []string{"prompt_tokens_total", "generation_tokens_total", "generation_tokens_running"} {
		value, ok := raw["tensorfold:"+name]
		if !ok || value < 0 {
			return nil, fmt.Errorf("missing or invalid native TensorFold metric %s", name)
		}
	}
	metrics := map[string]float64{}
	for target, source := range map[string]string{
		"prompt_tokens_total":                   "prompt_tokens_total",
		"num_requests_running":                  "num_requests_running",
		"num_requests_waiting":                  "num_requests_waiting",
		"kv_cache_usage_perc":                   "kv_cache_usage_perc",
		"spec_decode_num_draft_tokens_total":    "spec_decode_num_draft_tokens_total",
		"spec_decode_num_accepted_tokens_total": "spec_decode_num_accepted_tokens_total",
		"e2e_request_latency_seconds_sum":       "e2e_request_latency_seconds_sum",
		"e2e_request_latency_seconds_count":     "e2e_request_latency_seconds_count",
		"request_success_total":                 "e2e_request_latency_seconds_count",
		"time_to_first_token_seconds_sum":       "time_to_first_token_seconds_sum",
		"time_to_first_token_seconds_count":     "time_to_first_token_seconds_count",
		"inter_token_latency_seconds_sum":       "request_time_per_output_token_seconds_sum",
		"inter_token_latency_seconds_count":     "request_time_per_output_token_seconds_count",
		"num_preemptions_total":                 "preemptions_total",
		"prefix_cache_queries_total":            "prefix_cache_queries_total",
		"prefix_cache_hits_total":               "prefix_cache_hits_total",
	} {
		if value, ok := raw["tensorfold:"+source]; ok {
			metrics["vllm:"+target] = value
		}
	}
	copyTensorFoldCache(metrics, raw)
	total := raw["tensorfold:generation_tokens_total"] + raw["tensorfold:generation_tokens_running"]
	if math.IsInf(total, 0) {
		return nil, fmt.Errorf("native TensorFold generation counter overflow")
	}
	metrics["vllm:generation_tokens_total"] = total
	return metrics, nil
}

func copyTensorFoldCache(metrics, raw map[string]float64) {
	for source, target := range map[string]string{
		"prompt_cache_evictions_total":   "prompt_cache_evictions",
		"disk_cache_evictions_total":     "disk_evictions",
		"disk_cache_held_bytes":          "disk_held_bytes",
		"disk_cache_capacity_bytes":      "disk_cap_bytes",
		"disk_cache_written_bytes_total": "disk_written_bytes",
		"disk_cache_read_bytes_total":    "disk_read_bytes",
	} {
		if value, ok := raw["tensorfold:"+source]; ok && value >= 0 {
			metrics["tensorfold:"+target] = value
		}
	}
	for _, name := range []string{
		"tensorfold:prompt_cache_bytes", "tensorfold:prompt_cache_states",
		"tensorfold:prompt_cache_lookups_total:evicted", "tensorfold:prompt_cache_lost_tokens_total:evicted",
		"tensorfold:prompt_tokens_cached_total", "tensorfold:request_prefill_seconds_sum",
	} {
		if value, ok := raw[name]; ok && value >= 0 {
			metrics[name] = value
		}
	}
}

// AddTensorFoldStats reads aggregate counters only. The native dashboard is optional.
func AddTensorFoldStats(metricsURL string, metrics map[string]float64) error {
	endpoint, err := url.Parse(metricsURL)
	if err != nil || !strings.HasSuffix(endpoint.Path, "/metrics") {
		return fmt.Errorf("metrics URL has no /metrics path")
	}
	endpoint.Path = strings.TrimSuffix(endpoint.Path, "/metrics") + "/stats"
	endpoint.RawPath, endpoint.RawQuery = "", ""
	client := http.Client{Timeout: 1500 * time.Millisecond, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Get(endpoint.String())
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("stats endpoint returned %s", resp.Status)
	}
	var data struct {
		Prompt struct {
			Evicted *uint64 `json:"evicted"`
		} `json:"prompt_cache"`
		Disk struct {
			Evicted *uint64 `json:"evicted"`
			Held    *uint64 `json:"held_bytes"`
			Cap     *uint64 `json:"cap_bytes"`
			Written *uint64 `json:"written_bytes"`
			Read    *uint64 `json:"read_bytes"`
		} `json:"disk"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&data); err != nil {
		return err
	}
	for key, value := range map[string]*uint64{
		"prompt_cache_evictions": data.Prompt.Evicted, "disk_evictions": data.Disk.Evicted,
		"disk_held_bytes": data.Disk.Held, "disk_cap_bytes": data.Disk.Cap,
		"disk_written_bytes": data.Disk.Written, "disk_read_bytes": data.Disk.Read,
	} {
		if value != nil {
			metrics["tensorfold:"+key] = float64(*value)
		}
	}
	return nil
}

type tensorfoldHealth struct {
	completion, prompt, cached float64
}

func tensorfoldHealthCounters(metricsURL string) (tensorfoldHealth, error) {
	var result tensorfoldHealth
	endpoint, err := url.Parse(metricsURL)
	if err != nil || !strings.HasSuffix(endpoint.Path, "/metrics") {
		return result, fmt.Errorf("metrics URL has no /metrics path")
	}
	endpoint.Path = strings.TrimSuffix(endpoint.Path, "/metrics") + "/health"
	endpoint.RawPath = ""
	client := http.Client{Timeout: 1500 * time.Millisecond, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Get(endpoint.String())
	if err != nil {
		return result, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return result, fmt.Errorf("health endpoint returned %s", response.Status)
	}
	var payload struct {
		CompletionTokensTotal *float64 `json:"completion_tokens_total"`
		PromptTokensTotal     *float64 `json:"prompt_tokens_total"`
		CachedTokensTotal     *float64 `json:"cached_tokens_total"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&payload); err != nil {
		return result, err
	}
	if payload.CompletionTokensTotal == nil {
		return result, fmt.Errorf("health has no completion_tokens_total")
	}
	valid := func(v *float64) bool { return v != nil && !math.IsNaN(*v) && !math.IsInf(*v, 0) && *v >= 0 }
	if !valid(payload.CompletionTokensTotal) {
		return result, fmt.Errorf("invalid completion_tokens_total")
	}
	result.completion = *payload.CompletionTokensTotal
	result.cached = -1
	if valid(payload.PromptTokensTotal) && valid(payload.CachedTokensTotal) {
		result.prompt = *payload.PromptTokensTotal
		result.cached = *payload.CachedTokensTotal
	}
	return result, nil
}
