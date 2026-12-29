// Package vllm scrapes the Prometheus /metrics endpoint of a vLLM or TensorFold server.
package vllm

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var metricLineRe = regexp.MustCompile(`^([a-zA-Z0-9_:]+)(\{[^}]*\})?\s+([0-9eE\.\+\-]+)\s*$`)

// CacheConfig is the KV-cache configuration that vLLM exports as labels of
// the info gauges vllm:cache_config_info and vllm:kv_offload_config_info.
// Fields stay zero or empty when the endpoint does not export the gauge or
// a label, which keeps the display graceful across vLLM versions.
type CacheConfig struct {
	// KVCacheTokens is the total KV-cache capacity in tokens. It comes from
	// the kv_cache_size_tokens label, or from num_gpu_blocks * block_size
	// when that label is absent.
	KVCacheTokens float64
	NumGPUBlocks  float64
	BlockSize     float64
	// CacheDtype is the KV-cache data type, for example "fp8" or "auto".
	CacheDtype string
	// MemUtilFrac is the GPU-memory budget as a fraction of total VRAM,
	// the gpu_memory_utilization label.
	MemUtilFrac float64
	// OffloadGB is the CPU KV-offload capacity in GiB, 0 when disabled.
	OffloadGB float64
}

var promLabelRe = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)="((?:[^"\\]|\\.)*)"`)

// parsePrometheusLabels reads the key="value" pairs of a metric line's
// label braces. Prometheus escapes " and \ inside values; a value that does
// not unquote stays raw.
func parsePrometheusLabels(braces string) map[string]string {
	labels := map[string]string{}
	for _, match := range promLabelRe.FindAllStringSubmatch(braces, -1) {
		value := match[2]
		if unquoted, err := strconv.Unquote(`"` + value + `"`); err == nil {
			value = unquoted
		}
		labels[match[1]] = value
	}
	return labels
}

// withLabels merges one set of config labels into the cache config. Labels
// that are absent, "None", or not a number leave the field unchanged.
func (c CacheConfig) withLabels(labels map[string]string) CacheConfig {
	blocks := labelNumber(labels, "num_gpu_blocks")
	blockSize := labelNumber(labels, "block_size")
	if tokens := labelNumber(labels, "kv_cache_size_tokens"); tokens > 0 {
		c.KVCacheTokens = tokens
	} else if blocks > 0 && blockSize > 0 {
		c.KVCacheTokens = blocks * blockSize
	}
	if blocks > 0 {
		c.NumGPUBlocks = blocks
	}
	if blockSize > 0 {
		c.BlockSize = blockSize
	}
	if dtype := labels["cache_dtype"]; dtype != "" {
		c.CacheDtype = dtype
	}
	if frac := labelNumber(labels, "gpu_memory_utilization"); frac > 0 && frac <= 1 {
		c.MemUtilFrac = frac
	}
	if gb := labelNumber(labels, "kv_offloading_size"); gb > 0 {
		c.OffloadGB = gb
	}
	if bytes := labelNumber(labels, "cpu_kv_cache_size_bytes"); bytes > 0 && bytes/(1<<30) > c.OffloadGB {
		c.OffloadGB = bytes / (1 << 30)
	}
	return c
}

// labelNumber reads one label as a number. An absent label and values such
// as the "None" that Python writes read as 0.
func labelNumber(labels map[string]string, key string) float64 {
	value, err := strconv.ParseFloat(labels[key], 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0
	}
	return value
}

// Scrape reads a /metrics endpoint and returns the sum of each vllm: series
// plus the KV-cache config the endpoint exports as labels.
func Scrape(metricsURL string) (map[string]float64, CacheConfig, error) {
	client := http.Client{Timeout: 1500 * time.Millisecond}
	resp, err := client.Get(metricsURL)
	if err != nil {
		return nil, CacheConfig{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, CacheConfig{}, fmt.Errorf("metrics endpoint returned %s", resp.Status)
	}

	metrics := map[string]float64{}
	tensorfoldMetrics := map[string]float64{}
	var cache CacheConfig
	tensorfold := false
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		// Only vllm: series are used, and never histogram buckets. Most
		// lines of a real /metrics body are buckets, so skip them before
		// the regular expression.
		isTensorfold := strings.HasPrefix(line, "tensorfold:")
		if !isTensorfold && !strings.HasPrefix(line, "vllm:") {
			continue
		}
		if end := strings.IndexAny(line, "{ "); end > 0 && strings.HasSuffix(line[:end], "_bucket") {
			continue
		}
		m := metricLineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		name := m[1]
		if name == "tensorfold:prompt_cache_lookups_total" || name == "tensorfold:prompt_cache_lost_tokens_total" {
			if parsePrometheusLabels(m[2])["reason"] != "evicted" {
				continue
			}
			name += ":evicted"
		}
		// The config info gauges carry their data in the labels; their value
		// is always 1 and would only add noise to the numeric series.
		if name == "vllm:cache_config_info" || name == "vllm:kv_offload_config_info" {
			cache = cache.withLabels(parsePrometheusLabels(m[2]))
			continue
		}
		target := metrics
		if strings.HasPrefix(name, "tensorfold:") {
			tensorfold = true
			target = tensorfoldMetrics
		} else if !strings.HasPrefix(name, "vllm:") {
			continue
		}
		val, err := strconv.ParseFloat(m[3], 64)
		if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
			continue
		}
		// TensorFold reports KV occupancy per stream; the fullest stream is the pressure signal.
		if name == "tensorfold:kv_cache_usage_perc" {
			target[name] = max(target[name], val)
			continue
		}
		// sum across label variants (e.g. request_success_total has one line per finished_reason)
		total := target[name] + val
		if math.IsInf(total, 0) {
			return nil, CacheConfig{}, fmt.Errorf("metrics value overflow")
		}
		target[name] = total
	}
	if err := scanner.Err(); err != nil {
		return nil, CacheConfig{}, err
	}
	if len(metrics) == 0 {
		if tensorfold {
			normalized, err := normalizeTensorFoldMetrics(tensorfoldMetrics)
			return normalized, cache, err
		}
		return nil, CacheConfig{}, fmt.Errorf("no finite vllm metrics found")
	}
	if tensorfold {
		// TensorFold /metrics counts only finished requests; /health adds running replies.
		copyTensorFoldCache(metrics, tensorfoldMetrics)
		health, err := tensorfoldHealthCounters(metricsURL)
		if err != nil {
			return nil, CacheConfig{}, fmt.Errorf("tensorfold health: %w", err)
		}
		metrics["vllm:generation_tokens_total"] = math.Max(health.completion, metrics["vllm:generation_tokens_total"])
		// TensorFold exports no vllm:prefix_cache_* counters; same token-based semantics via /health.
		if _, ok := metrics["vllm:prefix_cache_queries_total"]; !ok && health.prompt > 0 && health.cached >= 0 {
			metrics["vllm:prefix_cache_queries_total"] = health.prompt
			metrics["vllm:prefix_cache_hits_total"] = math.Min(health.cached, health.prompt)
		}
	}
	return metrics, cache, nil
}

// ServedModelName returns the only model ID from /v1/models, or "".
func ServedModelName(metricsURL string) string {
	endpoint, err := url.Parse(metricsURL)
	if err != nil || !strings.HasSuffix(endpoint.Path, "/metrics") {
		return ""
	}
	endpoint.Path = strings.TrimSuffix(endpoint.Path, "/metrics") + "/v1/models"
	endpoint.RawPath = ""
	client := http.Client{Timeout: 1500 * time.Millisecond, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Get(endpoint.String())
	if err != nil {
		return ""
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return ""
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&payload); err != nil || len(payload.Data) != 1 {
		return ""
	}
	return payload.Data[0].ID
}
