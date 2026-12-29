// Package sample defines the data types that the API returns.
package sample

type Sample struct {
	Time       int64   `json:"t"`
	Running    float64 `json:"running"`
	Waiting    float64 `json:"waiting"`
	KVCachePct float64 `json:"kv_cache_pct"`
	// KV-cache configuration from the engine's cache_config_info metric.
	// Zero or empty means the endpoint does not export it.
	KVCacheTokens     float64       `json:"kv_cache_tokens,omitempty"`     // total capacity in tokens
	KVCacheDtype      string        `json:"kv_cache_dtype,omitempty"`      // e.g. "fp8" or "auto"
	GPUMemBudget      float64       `json:"gpu_mem_budget,omitempty"`      // gpu_memory_utilization fraction
	KVCacheOffloadGB  float64       `json:"kv_cache_offload_gb,omitempty"` // CPU KV offload in GiB
	PromptTokPerSec   float64       `json:"prompt_tps"`
	GenTokPerSec      float64       `json:"gen_tps"`
	GPUUtilPct        float64       `json:"gpu_util_pct"`
	GPUTempC          float64       `json:"gpu_temp_c"`
	GPUPowerW         float64       `json:"gpu_power_w"`
	GPUClockMHz       float64       `json:"gpu_clock_mhz"`
	GPUs              []GPUStat     `json:"gpus,omitempty"`
	GPUModels         []GPUModelMem `json:"gpu_models,omitempty"`
	GPUProcs          []GPUProc     `json:"gpu_procs,omitempty"`
	TTFTMs            float64       `json:"ttft_ms"`
	InterTokenMs      float64       `json:"inter_token_ms"`
	E2ELatencyMs      float64       `json:"e2e_latency_ms"`
	PrefixCacheHitPct float64       `json:"prefix_cache_hit_pct"`
	PromptCacheGB     float64       `json:"prompt_cache_gb"`
	PromptCacheStates float64       `json:"prompt_cache_states"`

	// Omit unavailable sensors and counters. A reported zero is a valid sample.
	CacheEvictionMisses *float64 `json:"cache_eviction_misses,omitempty"`
	CacheLostTokens     *float64 `json:"cache_lost_tokens,omitempty"`
	CachedPromptTokens  *float64 `json:"cached_prompt_tokens,omitempty"`
	PrefillSeconds      *float64 `json:"prefill_seconds,omitempty"`
	CacheEvictions      *float64 `json:"cache_evictions,omitempty"`
	DiskEvictions       *float64 `json:"disk_evictions,omitempty"`
	DiskHeldBytes       *float64 `json:"disk_held_bytes,omitempty"`
	DiskCapBytes        *float64 `json:"disk_cap_bytes,omitempty"`
	DiskWrittenBytes    *float64 `json:"disk_written_bytes,omitempty"`
	DiskReadBytes       *float64 `json:"disk_read_bytes,omitempty"`
	CPUTempC            *float64 `json:"cpu_temp_c,omitempty"`

	PreemptionsTotal  float64 `json:"preemptions_total"`
	CompletedRequests float64 `json:"completed_requests"`
	ReqPerSec         float64 `json:"req_per_sec"`
	SpecAcceptPct     float64 `json:"spec_accept_pct"`
	SpecMeanAccepted  float64 `json:"spec_mean_accepted"`
	CPUUtilPct        float64 `json:"cpu_util_pct"`
	CPUClockMHz       float64 `json:"cpu_clock_mhz"`
	MemUsedPct        float64 `json:"mem_used_pct"`
	MemUsedGB         float64 `json:"mem_used_gb"`
	MemTotalGB        float64 `json:"mem_total_gb"`
	NetRxMbps         float64 `json:"net_rx_mbps"`
	NetTxMbps         float64 `json:"net_tx_mbps"`
	PromptTokensCum   float64 `json:"-"`
	GenTokensCum      float64 `json:"-"`
}

// GPUStat is the hardware state of one GPU.
type GPUStat struct {
	Index              int     `json:"index"`
	UUID               string  `json:"-"`
	Name               string  `json:"name,omitempty"`
	Vendor             string  `json:"vendor,omitempty"`
	VRAMUsedMB         float64 `json:"vram_used_mb"`
	VRAMTotalMB        float64 `json:"vram_total_mb"`
	UtilPct            float64 `json:"util_pct"`
	MemUtilPct         float64 `json:"mem_util_pct"`
	MemUtilUnavailable bool    `json:"mem_util_unavailable,omitempty"`
	TempC              float64 `json:"temp_c"`
	PowerW             float64 `json:"power_w"`
	ClockMHz           float64 `json:"clock_mhz"`

	// Diagnostic fields. Zero or empty means the GPU tool did not report
	// them: a passively cooled card has no fan speed, and amd-smi reports no
	// PCIe or memory clock.
	PowerLimitW float64 `json:"power_limit_w,omitempty"`
	MemClockMHz float64 `json:"mem_clock_mhz,omitempty"`
	FanPct      float64 `json:"fan_pct,omitempty"`
	PCIEGenCur  int     `json:"pcie_gen_cur,omitempty"`
	PCIEGenMax  int     `json:"pcie_gen_max,omitempty"`
	PCIELaneCur int     `json:"pcie_lane_cur,omitempty"`
	PCIELaneMax int     `json:"pcie_lane_max,omitempty"`
	// Throttle lists the active clock-throttle reasons, for example
	// "SW Power Cap" or "HW Thermal Slowdown". GPU idle is not a reason: a
	// server between requests is idle by design.
	Throttle []string `json:"throttle,omitempty"`
}

// GPUModelMem is the VRAM that one model uses on one GPU. Model is the key
// of a configured model, or OtherModel for memory that belongs to no known
// model.
type GPUModelMem struct {
	GPU   int     `json:"gpu"`
	Model string  `json:"model"`
	MB    float64 `json:"mb"`
	// Separate from driver memory: anonymous pages may include mapped GPU buffers.
	AnonMB float64 `json:"anon_mb,omitempty"`
}

// GPUProc is one process on one GPU: the VRAM it holds, its command name,
// and the engine utilization (SM, encoder, decoder percent). The utilization
// is null when the GPU tool does not report it, which is the case on AMD
// hosts; 0 means the process reported but did not use the engine.
type GPUProc struct {
	GPU  int      `json:"gpu"`
	PID  int      `json:"pid"`
	Name string   `json:"name,omitempty"`
	MB   float64  `json:"mb"`
	SM   *float64 `json:"sm_pct,omitempty"`
	Enc  *float64 `json:"enc_pct,omitempty"`
	Dec  *float64 `json:"dec_pct,omitempty"`
}

type TokenWindow struct {
	PromptTokens float64 `json:"prompt_tokens"`
	GenTokens    float64 `json:"gen_tokens"`
	TotalTokens  float64 `json:"total_tokens"`
}

type TokenUsage struct {
	LastHour TokenWindow `json:"last_hour"`
	Last24h  TokenWindow `json:"last_24h"`
}

type ModelOverview struct {
	Key  string `json:"key"`
	Name string `json:"name"`
	// Label is the display label: the name, tagged to stay unique when
	// several instances serve the same model name.
	Label string `json:"label,omitempty"`
	// Port is the port the instance listens on. The UI uses it to tell apart
	// instances that share a model name and the same GPUs.
	Port     string     `json:"port,omitempty"`
	NodeKey  string     `json:"node_key"`
	NodeName string     `json:"node_name"`
	Online   bool       `json:"online"`
	Latest   Sample     `json:"latest"`
	Info     ServerInfo `json:"info"`
	Tokens   TokenUsage `json:"tokens"`
}

// ServerInfo is static-ish serving config, polled at a lower rate than metrics.
type ServerInfo struct {
	Model                string `json:"model"`
	ServedModelName      string `json:"served_model_name"`
	MaxModelLen          string `json:"max_model_len"`
	GPUMemUtilization    string `json:"gpu_memory_utilization"`
	MaxNumBatchedTokens  string `json:"max_num_batched_tokens"`
	SpeculativeConfig    string `json:"speculative_config"`
	VLLMVersion          string `json:"vllm_version"`
	KernelVersion        string `json:"kernel_version"`
	ServiceActiveSince   string `json:"service_active_since"`
	ServiceUptimeSeconds int64  `json:"service_uptime_seconds"`
	ServiceRestarts      string `json:"service_restarts"`
}
