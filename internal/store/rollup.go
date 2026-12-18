package store

import (
	"sort"
	"time"

	"github.com/awlx/vllm-dashboard/internal/sample"
)

// AppendLongSample adds one 24h point per LongInterval. The point is the
// average of all polls since the previous point, so the 24h charts do not
// depend on the poll interval. The schedule stays anchored to whole minutes
// after the first point, unless polling stops for two intervals or more.
func AppendLongSample(state *ModelState, s sample.Sample, now time.Time) {
	state.Rollup.add(s)
	if !state.LastLongSample.IsZero() && now.Sub(state.LastLongSample) < LongInterval {
		return
	}
	state.LongHistory = append(state.LongHistory, state.Rollup.result(s))
	if len(state.LongHistory) > LongSize {
		state.LongHistory = state.LongHistory[len(state.LongHistory)-LongSize:]
	}
	state.Rollup = Rollup{}
	if state.LastLongSample.IsZero() || now.Sub(state.LastLongSample) >= 2*LongInterval {
		state.LastLongSample = now
	} else {
		state.LastLongSample = state.LastLongSample.Add(LongInterval)
	}
}

// Rollup averages samples. Gauges and rates use all samples. Latency
// and speculative-decoding values use only samples with activity, because a
// zero there means "no requests in this poll", not "zero latency".
// Counters and cumulative ratios use the latest sample. Per-GPU gauges are
// averaged per GPU so the 24h charts can draw one line per GPU.
type Rollup struct {
	count       int
	sum         sample.Sample
	activeCount [5]int
	gpuSums     map[int]*gpuSum
}

// gpuFieldCount counts the gauge fields of sample.GPUStat that the rollup
// averages: util, mem util, temperature, power, clock, and VRAM used/total.
const gpuFieldCount = 7

func gpuFields(s *sample.GPUStat) [gpuFieldCount]*float64 {
	return [gpuFieldCount]*float64{&s.UtilPct, &s.MemUtilPct, &s.TempC, &s.PowerW, &s.ClockMHz, &s.VRAMUsedMB, &s.VRAMTotalMB}
}

// gpuSum accumulates the gauge fields of one GPU over the rollup window.
// Counts track how many polls contributed each field.
type gpuSum struct {
	name   string
	sums   [gpuFieldCount]float64
	counts [gpuFieldCount]int
}

func averagedFields(s *sample.Sample) [18]*float64 {
	return [18]*float64{&s.Running, &s.Waiting, &s.KVCachePct, &s.PromptTokPerSec, &s.GenTokPerSec, &s.ReqPerSec,
		&s.GPUUtilPct, &s.GPUTempC, &s.GPUPowerW, &s.GPUClockMHz, &s.CPUUtilPct, &s.CPUClockMHz,
		&s.MemUsedPct, &s.MemUsedGB, &s.NetRxMbps, &s.NetTxMbps, &s.PromptCacheGB, &s.PromptCacheStates}
}

func activeFields(s *sample.Sample) [5]*float64 {
	return [5]*float64{&s.TTFTMs, &s.InterTokenMs, &s.E2ELatencyMs, &s.SpecAcceptPct, &s.SpecMeanAccepted}
}

func (r *Rollup) add(s sample.Sample) {
	r.count++
	sums := averagedFields(&r.sum)
	for index, value := range averagedFields(&s) {
		*sums[index] += *value
	}
	activeSums := activeFields(&r.sum)
	for index, value := range activeFields(&s) {
		if *value > 0 {
			*activeSums[index] += *value
			r.activeCount[index]++
		}
	}
	for _, gpu := range s.GPUs {
		if r.gpuSums == nil {
			r.gpuSums = make(map[int]*gpuSum)
		}
		acc := r.gpuSums[gpu.Index]
		if acc == nil {
			acc = &gpuSum{}
			r.gpuSums[gpu.Index] = acc
		}
		if gpu.Name != "" {
			acc.name = gpu.Name
		}
		for index, value := range gpuFields(&gpu) {
			acc.sums[index] += *value
			acc.counts[index]++
		}
	}
}

func (r *Rollup) result(latest sample.Sample) sample.Sample {
	out := latest
	if r.count == 0 {
		return out
	}
	sums := averagedFields(&r.sum)
	for index, field := range averagedFields(&out) {
		*field = *sums[index] / float64(r.count)
	}
	activeSums := activeFields(&r.sum)
	for index, field := range activeFields(&out) {
		*field = 0
		if r.activeCount[index] > 0 {
			*field = *activeSums[index] / float64(r.activeCount[index])
		}
	}
	out.GPUs = r.resultGPUs()
	// Model attribution and the process list belong to the moment of the
	// latest poll, not to the window; they must not freeze into stored
	// points.
	out.GPUModels = nil
	out.GPUProcs = nil
	return out
}

// resultGPUs builds the per-GPU averages of the window, ordered by GPU
// index. It returns nil when the window saw no GPUs. Model attribution is
// not part of the window and stays on the latest sample only.
func (r *Rollup) resultGPUs() []sample.GPUStat {
	if len(r.gpuSums) == 0 {
		return nil
	}
	indexes := make([]int, 0, len(r.gpuSums))
	for index := range r.gpuSums {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	out := make([]sample.GPUStat, 0, len(indexes))
	for _, index := range indexes {
		acc := r.gpuSums[index]
		stat := sample.GPUStat{Index: index, Name: acc.name}
		fields := gpuFields(&stat)
		for field, value := range fields {
			if acc.counts[field] > 0 {
				*value = acc.sums[field] / float64(acc.counts[field])
			}
		}
		out = append(out, stat)
	}
	return out
}
