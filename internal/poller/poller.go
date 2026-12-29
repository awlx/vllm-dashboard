// Package poller reads the host and the local models at a fixed interval
// and writes the results to the store.
package poller

import (
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/awlx/vllm-dashboard/internal/collect/gpu"
	"github.com/awlx/vllm-dashboard/internal/collect/host"
	"github.com/awlx/vllm-dashboard/internal/collect/process"
	"github.com/awlx/vllm-dashboard/internal/collect/vllm"
	"github.com/awlx/vllm-dashboard/internal/config"
	"github.com/awlx/vllm-dashboard/internal/discovery"
	"github.com/awlx/vllm-dashboard/internal/sample"
	"github.com/awlx/vllm-dashboard/internal/store"
)

// Poller keeps the counters that it needs to compute host rates.
type Poller struct {
	store                     *store.Store
	gpus                      *gpu.Sampler
	procs                     *process.Cache
	lastCPUTotal, lastCPUIdle float64
	lastNetRx, lastNetTx      float64
	lastSystemScrape          time.Time

	discover     func() []config.Model
	tracker      *discovery.Tracker
	lastDiscover time.Time
}

const (
	// DiscoverEvery is the time between two model discovery runs.
	DiscoverEvery = 30 * time.Second
	// DiscoverGrace is the time that a stopped discovered model stays in
	// the list. The UI shows it as offline during this time.
	DiscoverGrace = 5 * time.Minute
)

// New returns a poller that writes to st. If discover is not nil, the
// poller calls it every DiscoverEvery. It adds new models to st and
// removes discovered models that stopped more than DiscoverGrace ago.
//
// The poller reads GPU values from the gpus sampler and process data from
// the procs cache.
func New(st *store.Store, gpus *gpu.Sampler, procs *process.Cache, discover func() []config.Model) *Poller {
	return &Poller{store: st, gpus: gpus, procs: procs, discover: discover, tracker: discovery.NewTracker(DiscoverGrace), lastDiscover: time.Now()}
}

// Run polls on a fixed cadence. A ticker never runs polls in parallel:
// if one poll is slow, the next poll starts when it ends.
func (p *Poller) Run() {
	ticker := time.NewTicker(p.store.Interval())
	defer ticker.Stop()
	for {
		if p.discover != nil && time.Since(p.lastDiscover) >= DiscoverEvery {
			p.Discover()
		}
		p.Poll()
		<-ticker.C
	}
}

// Discover runs discovery once and updates the model list in the store.
// The keys of known models do not change. A name that is still automatic
// stays pending: NameModels resolves it from /v1/models once the server
// answers, for example a remote server that was unreachable at startup.
func (p *Poller) Discover() {
	now := time.Now()
	p.lastDiscover = now
	known := p.store.Models()
	fixed := make([]config.Model, len(known))
	for index, model := range known {
		model.KeyAuto = false
		fixed[index] = model
	}
	updated, removed := p.tracker.Update(fixed, p.discover(), now)
	for _, model := range removed {
		log.Printf("removed model %s at %s", model.Key, model.MetricsURL)
		p.invalidate(model.Key)
	}
	for _, model := range p.store.SetModels(discovery.NameModels(updated, vllm.ServedModelName)) {
		p.invalidate(model.Key)
		startedAt := process.StartedAt(model)
		p.store.Update(model.Key, func(state *store.ModelState) { state.CounterStartedAt = startedAt })
		log.Printf("discovered model %s at %s", model.Key, model.MetricsURL)
	}
}

func (p *Poller) invalidate(key string) {
	if p.procs != nil {
		p.procs.Invalidate(key)
	}
}

// Poll reads the host once and then all local models in parallel.
func (p *Poller) Poll() {
	cpuTotal, cpuIdle := host.CPUTimes()
	cpuClock := host.CPUClockMHz()
	memUsedGB, memTotalGB, memUsedPct := host.Memory()
	netRx, netTx := host.Network()
	now := time.Now()
	gpuReading := p.gpus.Latest(now)

	shared := sample.Sample{
		Time:       now.UnixMilli(),
		GPUUtilPct: gpuReading.Util, GPUTempC: gpuReading.Temp, GPUPowerW: gpuReading.Power, GPUClockMHz: gpuReading.Clock,
		GPUs:        gpuReading.GPUs,
		GPUModels:   attributeGPUModels(gpuReading, attributeGPUProcModels(gpuReading, p.store.Models())),
		GPUProcs:    attributeGPUProcs(gpuReading),
		CPUClockMHz: cpuClock,
		CPUTempC:    host.CPUTemperature(),
		MemUsedGB:   memUsedGB, MemTotalGB: memTotalGB, MemUsedPct: memUsedPct,
	}

	if !p.lastSystemScrape.IsZero() {
		dt := now.Sub(p.lastSystemScrape).Seconds()
		if dt > 0 {
			dTotal := cpuTotal - p.lastCPUTotal
			dIdle := cpuIdle - p.lastCPUIdle
			if dTotal > 0 {
				shared.CPUUtilPct = (1 - dIdle/dTotal) * 100
			}
			shared.NetRxMbps = (netRx - p.lastNetRx) * 8 / 1e6 / dt
			shared.NetTxMbps = (netTx - p.lastNetTx) * 8 / 1e6 / dt
		}
	}
	p.lastCPUTotal, p.lastCPUIdle = cpuTotal, cpuIdle
	p.lastNetRx, p.lastNetTx = netRx, netTx
	p.lastSystemScrape = now

	p.store.SetHost(shared)

	// Scrape models in parallel, so that one slow or offline model does not
	// delay the samples of the other models.
	var wg sync.WaitGroup
	for _, model := range p.store.Models() {
		wg.Go(func() { p.pollModel(model, shared, now) })
	}
	wg.Wait()
}

// attributeGPUProcModels resolves the model key of each GPU process in the
// reading from its command line, or the pseudo-model other.
func attributeGPUProcModels(reading gpu.Reading, models []config.Model) map[int]string {
	if len(reading.Procs) == 0 {
		return nil
	}
	pids := make([]int, len(reading.Procs))
	for i, proc := range reading.Procs {
		pids[i] = proc.PID
	}
	return process.Attribute(models, pids)
}

// attributeGPUProcs turns the per-process state of a reading into the
// process list of the sample: processes on a GPU that is not in the reading
// are dropped, the rest is sorted by GPU and then by VRAM.
func attributeGPUProcs(reading gpu.Reading) []sample.GPUProc {
	if len(reading.Procs) == 0 {
		return nil
	}
	byUUID := map[string]int{}
	for _, gpu := range reading.GPUs {
		byUUID[gpu.UUID] = gpu.Index
	}
	result := make([]sample.GPUProc, 0, len(reading.Procs))
	for _, proc := range reading.Procs {
		index, ok := byUUID[proc.UUID]
		if !ok {
			continue
		}
		result = append(result, sample.GPUProc{
			GPU: index, PID: proc.PID, Name: proc.Name, MB: proc.MB,
			SM: proc.SM, Enc: proc.Enc, Dec: proc.Dec,
		})
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].GPU != result[j].GPU {
			return result[i].GPU < result[j].GPU
		}
		return result[i].MB > result[j].MB
	})
	return result
}

// attributeGPUModels joins the per-process GPU memory of a reading to a GPU
// by the GPU UUID and sums the memory of all processes that keys maps to
// the same model on the same GPU. Processes on a GPU that is not in the
// reading are dropped.
func attributeGPUModels(reading gpu.Reading, keys map[int]string) []sample.GPUModelMem {
	return modelMemory(reading, keys, process.AnonymousMB)
}

func modelMemory(reading gpu.Reading, keys map[int]string, anonymousMB func(int) (float64, error)) []sample.GPUModelMem {
	if len(reading.Procs) == 0 {
		return nil
	}
	byUUID := map[string]int{}
	for _, gpu := range reading.GPUs {
		if gpu.UUID != "" {
			byUUID[gpu.UUID] = gpu.Index
		}
	}
	type pair struct {
		gpu   int
		model string
	}
	// Host counters belong to the process, not to each GPU it uses.
	shared := len(reading.GPUs) == 1 && reading.GPUs[0].VRAMTotalMB == 0 &&
		strings.Contains(strings.ToUpper(reading.GPUs[0].Name), "GB10")
	sums := map[pair]float64{}
	anon := map[pair]float64{}
	seen := map[int]bool{}
	for _, proc := range reading.Procs {
		index, ok := byUUID[proc.UUID]
		if !ok {
			continue
		}
		k := pair{index, keys[proc.PID]}
		sums[k] += proc.MB
		if shared && k.model != "" && k.model != process.OtherModel && !seen[proc.PID] {
			seen[proc.PID] = true
			// A process can exit between the driver query and the status read.
			if mb, err := anonymousMB(proc.PID); err == nil {
				anon[k] += mb
			}
		}
	}
	result := make([]sample.GPUModelMem, 0, len(sums))
	for pair, mb := range sums {
		result = append(result, sample.GPUModelMem{GPU: pair.gpu, Model: pair.model, MB: mb, AnonMB: anon[pair]})
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].GPU != result[j].GPU {
			return result[i].GPU < result[j].GPU
		}
		return result[i].Model < result[j].Model
	})
	return result
}

func (p *Poller) pollModel(model config.Model, shared sample.Sample, now time.Time) {
	metrics, cache, err := vllm.Scrape(model.MetricsURL)
	if err == nil && model.TensorFoldStats {
		if statsErr := vllm.AddTensorFoldStats(model.MetricsURL, metrics); statsErr != nil {
			log.Printf("%s TensorFold stats unavailable: %v", model.Key, statsErr)
		}
	}
	if err == nil && !p.store.LastPollSuccess(model.Key) {
		// The engine came back, maybe with a new process or model.
		p.procs.Invalidate(model.Key)
	}
	identity, _ := p.procs.Identity(model)
	p.store.Update(model.Key, func(state *store.ModelState) {
		s, at := recordScrape(state, model, identity, shared, metrics, cache, err, now)
		p.store.Append(state, s, at)
	})
}

// recordScrape updates the counters of state and returns the new sample
// and its time. The caller appends the sample to the history.
func recordScrape(state *store.ModelState, model config.Model, identity sample.ServerInfo, shared sample.Sample, metrics map[string]float64, cache vllm.CacheConfig, err error, now time.Time) (sample.Sample, time.Time) {
	state.ModelName = process.DisplayName(identity, model.Name)
	s := shared
	// Model timestamps describe completion of this scrape, not the beginning
	// of a potentially long sequential poll of all configured models.
	now = time.Now()
	s.Time = now.UnixMilli()
	state.LastPollSuccess = err == nil

	if err != nil {
		log.Printf("%s scrape error: %v", model.Key, err)
		s.PromptTokensCum = state.LastPromptTokens
		s.GenTokensCum = state.LastGenTokens
	} else {
		s.Running = metrics["vllm:num_requests_running"]
		s.Waiting = metrics["vllm:num_requests_waiting"]
		s.KVCachePct = metrics["vllm:kv_cache_usage_perc"] * 100
		s.KVCacheTokens = cache.KVCacheTokens
		s.KVCacheDtype = cache.CacheDtype
		s.GPUMemBudget = cache.MemUtilFrac
		s.KVCacheOffloadGB = cache.OffloadGB
		s.PreemptionsTotal = metrics["vllm:num_preemptions_total"]
		s.CompletedRequests = metrics["vllm:request_success_total"]

		queries := metrics["vllm:prefix_cache_queries_total"]
		hits := metrics["vllm:prefix_cache_hits_total"]
		if queries > 0 {
			s.PrefixCacheHitPct = hits / queries * 100
		}
		s.PromptCacheGB = metrics["tensorfold:prompt_cache_bytes"] / (1 << 30)
		s.PromptCacheStates = metrics["tensorfold:prompt_cache_states"]
		optional := func(key string) *float64 {
			if value, ok := metrics["tensorfold:"+key]; ok {
				return &value
			}
			return nil
		}
		s.CacheEvictionMisses = optional("prompt_cache_lookups_total:evicted")
		s.CacheLostTokens = optional("prompt_cache_lost_tokens_total:evicted")
		s.CachedPromptTokens = optional("prompt_tokens_cached_total")
		s.PrefillSeconds = optional("request_prefill_seconds_sum")
		s.CacheEvictions = optional("prompt_cache_evictions")
		s.DiskEvictions = optional("disk_evictions")
		s.DiskHeldBytes = optional("disk_held_bytes")
		s.DiskCapBytes = optional("disk_cap_bytes")
		s.DiskWrittenBytes = optional("disk_written_bytes")
		s.DiskReadBytes = optional("disk_read_bytes")

		promptTok := metrics["vllm:prompt_tokens_total"]
		genTok := metrics["vllm:generation_tokens_total"]
		s.PromptTokensCum = promptTok
		s.GenTokensCum = genTok
		ttftSum := metrics["vllm:time_to_first_token_seconds_sum"]
		ttftCount := metrics["vllm:time_to_first_token_seconds_count"]
		itlSum := metrics["vllm:inter_token_latency_seconds_sum"]
		itlCount := metrics["vllm:inter_token_latency_seconds_count"]
		e2eSum := metrics["vllm:e2e_request_latency_seconds_sum"]
		e2eCount := metrics["vllm:e2e_request_latency_seconds_count"]
		specAccepted := metrics["vllm:spec_decode_num_accepted_tokens_total"]
		specDraft := metrics["vllm:spec_decode_num_draft_tokens_total"]

		if !state.LastScrape.IsZero() {
			dt := now.Sub(state.LastScrape).Seconds()
			if dt > 0 {
				pps := (promptTok - state.LastPromptTokens) / dt
				gps := (genTok - state.LastGenTokens) / dt
				if pps > 0 {
					s.PromptTokPerSec = pps
				}
				if gps > 0 {
					s.GenTokPerSec = gps
				}
				dReq := s.CompletedRequests - state.LastCompletedRequests
				if dReq > 0 {
					s.ReqPerSec = dReq / dt
				}
			}
			dCount := ttftCount - state.LastTTFTCount
			if dCount > 0 {
				s.TTFTMs = (ttftSum - state.LastTTFTSum) / dCount * 1000
			}
			dITLCount := itlCount - state.LastITLCount
			if dITLCount > 0 {
				s.InterTokenMs = (itlSum - state.LastITLSum) / dITLCount * 1000
			}
			dE2ECount := e2eCount - state.LastE2ECount
			if dE2ECount > 0 {
				s.E2ELatencyMs = (e2eSum - state.LastE2ESum) / dE2ECount * 1000
			}
			dSpecDraft := specDraft - state.LastSpecDraft
			dSpecAccepted := specAccepted - state.LastSpecAccepted
			if dSpecDraft > 0 {
				s.SpecAcceptPct = dSpecAccepted / dSpecDraft * 100
			}
			dReqTotal := s.CompletedRequests - state.LastCompletedRequests
			if dReqTotal > 0 {
				s.SpecMeanAccepted = dSpecAccepted / dReqTotal
			}
		}
		state.LastPromptTokens = promptTok
		state.LastGenTokens = genTok
		state.LastTTFTSum, state.LastTTFTCount = ttftSum, ttftCount
		state.LastITLSum, state.LastITLCount = itlSum, itlCount
		state.LastE2ESum, state.LastE2ECount = e2eSum, e2eCount
		state.LastSpecAccepted, state.LastSpecDraft = specAccepted, specDraft
		state.LastCompletedRequests = s.CompletedRequests
		state.LastScrape = now
	}
	return s, now
}
