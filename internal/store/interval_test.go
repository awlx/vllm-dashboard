package store

import (
	"testing"
	"time"

	"github.com/awlx/vllm-dashboard/internal/config"
	"github.com/awlx/vllm-dashboard/internal/sample"
)

func TestHistorySizeCoversWindow(t *testing.T) {
	for interval, want := range map[string]int{
		"2s":    150,
		"1s":    300,
		"500ms": 600,
		"7s":    43,
		"10s":   30,
	} {
		st := New(config.Config{PollInterval: interval})
		if got := st.HistorySize(); got != want {
			t.Errorf("HistorySize(%v) = %d, want %d", interval, got, want)
		}
	}
}

func TestDefaultIntervalWindows(t *testing.T) {
	st := New(config.Default())
	if st.Interval() != time.Second || st.HistorySize() != 300 || st.OnlineWindow() != 6*time.Second {
		t.Fatalf("interval=%v history=%d online=%v", st.Interval(), st.HistorySize(), st.OnlineWindow())
	}
	st = New(config.Config{PollInterval: "2s"})
	if st.HistorySize() != 150 || st.OnlineWindow() != 6*time.Second {
		t.Fatalf("2s: history=%d online=%v", st.HistorySize(), st.OnlineWindow())
	}
}

func TestAppendTrimsHistoryToWindow(t *testing.T) {
	st := New(config.Config{PollInterval: "10s"})
	state := &ModelState{}
	now := time.Now()
	for index := range 40 {
		st.Append(state, sample.Sample{}, now.Add(time.Duration(index)*10*time.Second))
	}
	if got := len(state.History); got != 30 {
		t.Fatalf("history length %d, want 30", got)
	}
}

func TestLongHistoryAveragesPollsPerMinute(t *testing.T) {
	for _, interval := range []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 10 * time.Second} {
		state := &ModelState{}
		start := time.Unix(1_700_000_000, 0)
		polls := int(10*time.Minute/interval) + 1
		for index := range polls {
			now := start.Add(time.Duration(index) * interval)
			s := sample.Sample{Time: now.UnixMilli(), GenTokPerSec: 100, GPUUtilPct: 50, GenTokensCum: float64(index), PrefixCacheHitPct: float64(index)}
			if index%2 == 1 {
				s.GenTokPerSec = 300
				s.TTFTMs = 40
			}
			AppendLongSample(state, s, now)
		}
		if len(state.LongHistory) != 11 {
			t.Fatalf("%v: %d long samples, want 11", interval, len(state.LongHistory))
		}
		for index, s := range state.LongHistory[1:] {
			if got := time.UnixMilli(s.Time).Sub(time.UnixMilli(state.LongHistory[index].Time)); got != LongInterval {
				t.Fatalf("%v: long sample %d spacing %v", interval, index+1, got)
			}
			if s.GenTokPerSec < 190 || s.GenTokPerSec > 210 || s.GPUUtilPct != 50 {
				t.Fatalf("%v: rollup not averaged: %+v", interval, s)
			}
			if s.TTFTMs != 40 {
				t.Fatalf("%v: idle polls diluted latency: %v", interval, s.TTFTMs)
			}
		}
		last := state.LongHistory[len(state.LongHistory)-1]
		if last.GenTokensCum != float64(polls-1) || last.PrefixCacheHitPct != float64(polls-1) {
			t.Fatalf("%v: counters must use the latest sample: %+v", interval, last)
		}
	}
}

func TestLongHistoryRestartsScheduleAfterGap(t *testing.T) {
	state := &ModelState{}
	start := time.Unix(1_700_000_000, 0)
	AppendLongSample(state, sample.Sample{}, start)
	AppendLongSample(state, sample.Sample{}, start.Add(61*time.Second))
	if !state.LastLongSample.Equal(start.Add(LongInterval)) {
		t.Fatalf("schedule not anchored: %v", state.LastLongSample)
	}
	gap := start.Add(10 * time.Minute)
	AppendLongSample(state, sample.Sample{}, gap)
	if !state.LastLongSample.Equal(gap) || len(state.LongHistory) != 3 {
		t.Fatalf("schedule not restarted after gap: %v, %d", state.LastLongSample, len(state.LongHistory))
	}
}

// Long points carry the per-GPU averages of their window so the 24h charts
// can draw one line per GPU. Model attribution and the process list stay on
// the latest sample only and must not be frozen into stored points.
func TestLongHistoryAveragesGPUSlices(t *testing.T) {
	state := &ModelState{}
	start := time.Unix(1_700_000_000, 0)
	gpus := func(util0, util1 float64) []sample.GPUStat {
		return []sample.GPUStat{
			{Index: 1, Name: "gpu-b", UtilPct: util1, TempC: 70},
			{Index: 0, Name: "gpu-a", UtilPct: util0, TempC: 60},
		}
	}
	s := sample.Sample{
		Time:       start.UnixMilli(),
		GPUs:       gpus(20, 80),
		GPUModels:  []sample.GPUModelMem{{GPU: 0, Model: "m", MB: 1000}},
		GPUProcs:   []sample.GPUProc{{GPU: 0, PID: 42, MB: 1000}},
		GPUUtilPct: 50,
	}
	AppendLongSample(state, s, start)
	s.Time = start.Add(time.Second).UnixMilli()
	s.GPUs = gpus(60, 40)
	AppendLongSample(state, s, start.Add(time.Second))
	s.Time = start.Add(LongInterval).UnixMilli()
	s.GPUs = gpus(100, 0)
	AppendLongSample(state, s, start.Add(LongInterval))

	if len(state.LongHistory) != 2 {
		t.Fatalf("%d long samples, want 2", len(state.LongHistory))
	}
	if point := state.LongHistory[0]; len(point.GPUs) != 2 ||
		point.GPUs[0].Index != 0 || point.GPUs[0].UtilPct != 20 ||
		point.GPUs[1].Index != 1 || point.GPUs[1].UtilPct != 80 {
		t.Fatalf("first point not the single poll of its window: %+v", point.GPUs)
	}
	point := state.LongHistory[1]
	if point.GPUModels != nil {
		t.Fatalf("long point carries model attribution: %+v", point)
	}
	if point.GPUProcs != nil {
		t.Fatalf("long point carries the process list: %+v", point)
	}
	if len(point.GPUs) != 2 {
		t.Fatalf("long point has %d GPUs, want 2", len(point.GPUs))
	}
	// The second window holds the polls at +1s and +60s.
	if point.GPUs[0].Index != 0 || point.GPUs[0].Name != "gpu-a" || point.GPUs[0].UtilPct != 80 || point.GPUs[0].TempC != 60 {
		t.Fatalf("GPU 0 not averaged over the window: %+v", point.GPUs[0])
	}
	if point.GPUs[1].Index != 1 || point.GPUs[1].Name != "gpu-b" || point.GPUs[1].UtilPct != 20 || point.GPUs[1].TempC != 70 {
		t.Fatalf("GPU 1 not averaged over the window: %+v", point.GPUs[1])
	}
}
