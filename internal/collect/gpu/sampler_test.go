package gpu

import (
	"context"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/awlx/vllm-dashboard/internal/sample"
)

func TestParseNvidiaSMI(t *testing.T) {
	tests := []struct {
		name string
		out  string
		agg  [4]float64 // util, temp, power, clock
		gpus []sample.GPUStat
	}{
		{
			"unified memory with unavailable memory utilization",
			"0, GPU-0, NVIDIA GB10, N/A, N/A, 95, [N/A], 77, 59.7, 2450\n",
			[4]float64{95, 77, 59.7, 2450},
			[]sample.GPUStat{{Vendor: "nvidia", Index: 0, UUID: "GPU-0", Name: "NVIDIA GB10", UtilPct: 95, MemUtilUnavailable: true, TempC: 77, PowerW: 59.7, ClockMHz: 2450}},
		},
		{
			"one GPU",
			"0, GPU-uuid-0, NVIDIA A100 80GB, 51200, 81920, 45, 61, 61, 250.5, 1980\n",
			[4]float64{45, 61, 250.5, 1980},
			[]sample.GPUStat{{Vendor: "nvidia", Index: 0, UUID: "GPU-uuid-0", Name: "NVIDIA A100 80GB", VRAMUsedMB: 51200, VRAMTotalMB: 81920, UtilPct: 45, MemUtilPct: 61, TempC: 61, PowerW: 250.5, ClockMHz: 1980}},
		},
		{
			"two GPUs",
			"0, GPU-uuid-0, GPU One, 1000, 8000, 40, 20, 60, 200, 1800\n1, GPU-uuid-1, GPU Two, 2000, 8000, 60, 40, 70, 300, 2000\n",
			[4]float64{50, 65, 500, 1900},
			[]sample.GPUStat{
				{Vendor: "nvidia", Index: 0, UUID: "GPU-uuid-0", Name: "GPU One", VRAMUsedMB: 1000, VRAMTotalMB: 8000, UtilPct: 40, MemUtilPct: 20, TempC: 60, PowerW: 200, ClockMHz: 1800},
				{Vendor: "nvidia", Index: 1, UUID: "GPU-uuid-1", Name: "GPU Two", VRAMUsedMB: 2000, VRAMTotalMB: 8000, UtilPct: 60, MemUtilPct: 40, TempC: 70, PowerW: 300, ClockMHz: 2000},
			},
		},
		{
			"missing values",
			"0, GPU-uuid-0, GPU, [N/A], [N/A], 40, 60, [N/A], 300, 1800\n1, GPU-uuid-1, GPU, 2000, 8000, [N/A], 70, 300, [N/A], 1800\n",
			[4]float64{40, 300, 300, 1800},
			[]sample.GPUStat{
				{Vendor: "nvidia", Index: 0, UUID: "GPU-uuid-0", Name: "GPU", UtilPct: 40, MemUtilPct: 60, PowerW: 300, ClockMHz: 1800},
				{Vendor: "nvidia", Index: 1, UUID: "GPU-uuid-1", Name: "GPU", VRAMUsedMB: 2000, VRAMTotalMB: 8000, MemUtilPct: 70, TempC: 300, ClockMHz: 1800},
			},
		},
		{
			"quoted name with comma",
			"0, GPU-uuid-0, \"GPU One, 80GB\", 1000, 8000, 40, 20, 60, 200, 1800\n",
			[4]float64{40, 60, 200, 1800},
			[]sample.GPUStat{{Vendor: "nvidia", Index: 0, UUID: "GPU-uuid-0", Name: "GPU One, 80GB", VRAMUsedMB: 1000, VRAMTotalMB: 8000, UtilPct: 40, MemUtilPct: 20, TempC: 60, PowerW: 200, ClockMHz: 1800}},
		},
		{
			"all fields quoted",
			"\"0\", \"GPU-uuid-0\", \"GPU One\", \"1000\", \"8000\", \"40\", \"20\", \"60\", \"200\", \"1800\"\n",
			[4]float64{40, 60, 200, 1800},
			[]sample.GPUStat{{Vendor: "nvidia", Index: 0, UUID: "GPU-uuid-0", Name: "GPU One", VRAMUsedMB: 1000, VRAMTotalMB: 8000, UtilPct: 40, MemUtilPct: 20, TempC: 60, PowerW: 200, ClockMHz: 1800}},
		},
		{
			"diagnostics and throttle",
			"0, GPU-uuid-0, GPU, 1000, 8000, 40, 20, 60, 200, 1800, 350, 1593, 42, 5, 5, 16, 16, Active, Not Active, Not Active, Not Active, Active\n",
			[4]float64{40, 60, 200, 1800},
			[]sample.GPUStat{{Vendor: "nvidia", Index: 0, UUID: "GPU-uuid-0", Name: "GPU", VRAMUsedMB: 1000, VRAMTotalMB: 8000, UtilPct: 40, MemUtilPct: 20, TempC: 60, PowerW: 200, ClockMHz: 1800,
				PowerLimitW: 350, MemClockMHz: 1593, FanPct: 42, PCIEGenCur: 5, PCIEGenMax: 5, PCIELaneCur: 16, PCIELaneMax: 16,
				Throttle: []string{"SW Power Cap", "HW Power Brake"}}},
		},
		{
			"diagnostics unavailable",
			"0, GPU-uuid-0, GPU, 1000, 8000, 40, 20, 60, 200, 1800, [N/A], [N/A], [N/A], [N/A], [N/A], [N/A], [N/A], Not Active, Not Active, Not Active, Not Active, Not Active\n",
			[4]float64{40, 60, 200, 1800},
			[]sample.GPUStat{{Vendor: "nvidia", Index: 0, UUID: "GPU-uuid-0", Name: "GPU", VRAMUsedMB: 1000, VRAMTotalMB: 8000, UtilPct: 40, MemUtilPct: 20, TempC: 60, PowerW: 200, ClockMHz: 1800}},
		},
		{
			"no trailing newline",
			"0, GPU-uuid-0, GPU, 100, 1000, 10, 50, 100, 1000, 1000\n1, GPU-uuid-1, GPU, 200, 1000, 30, 50, 100, 1000, 1200",
			[4]float64{20, 100, 2000, 1100},
			[]sample.GPUStat{
				{Vendor: "nvidia", Index: 0, UUID: "GPU-uuid-0", Name: "GPU", VRAMUsedMB: 100, VRAMTotalMB: 1000, UtilPct: 10, MemUtilPct: 50, TempC: 100, PowerW: 1000, ClockMHz: 1000},
				{Vendor: "nvidia", Index: 1, UUID: "GPU-uuid-1", Name: "GPU", VRAMUsedMB: 200, VRAMTotalMB: 1000, UtilPct: 30, MemUtilPct: 50, TempC: 100, PowerW: 1000, ClockMHz: 1200},
			},
		},
		{"empty", "", [4]float64{0, 0, 0, 0}, nil},
		{"short line", "10, 20\n", [4]float64{0, 0, 0, 0}, nil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reading := parseNvidiaSMI([]byte(test.out))
			agg := [4]float64{reading.Util, reading.Temp, reading.Power, reading.Clock}
			for i, name := range []string{"util", "temp", "power", "clock"} {
				if math.Abs(agg[i]-test.agg[i]) > 1e-9 {
					t.Errorf("%s = %v, want %v", name, agg[i], test.agg[i])
				}
			}
			if len(reading.GPUs) != len(test.gpus) {
				t.Fatalf("got %d GPUs, want %d: %+v", len(reading.GPUs), len(test.gpus), reading.GPUs)
			}
			for index, want := range test.gpus {
				if got := reading.GPUs[index]; !reflect.DeepEqual(got, want) {
					t.Errorf("GPU %d = %+v, want %+v", index, got, want)
				}
			}
		})
	}
}

// The driver accepts only some diagnostic fields: the query carries exactly
// those fields, in the order of nvidiaDiagFields, and the parser consumes
// the columns the same way.
func TestParseNvidiaSMIPartialDiagnostics(t *testing.T) {
	// power.limit and the PCIe fields; memory clock, fan, and the throttle
	// reasons stay out.
	nvidiaDiag.mask = []int8{0, -1, -1, 0, 0, 0, 0, -1, -1, -1, -1, -1}
	defer func() { nvidiaDiag.mask = nil }()
	reading := parseNvidiaSMI([]byte("0, GPU-uuid-0, GPU, 1000, 8000, 40, 20, 60, 200, 1800, 350, 5, 5, 16, 16\n"))
	want := sample.GPUStat{Vendor: "nvidia", Index: 0, UUID: "GPU-uuid-0", Name: "GPU", VRAMUsedMB: 1000, VRAMTotalMB: 8000,
		UtilPct: 40, MemUtilPct: 20, TempC: 60, PowerW: 200, ClockMHz: 1800,
		PowerLimitW: 350, PCIEGenCur: 5, PCIEGenMax: 5, PCIELaneCur: 16, PCIELaneMax: 16}
	if len(reading.GPUs) != 1 || !reflect.DeepEqual(reading.GPUs[0], want) {
		t.Fatalf("got %+v, want %+v", reading.GPUs, want)
	}
}

func TestNvidiaDiagQuery(t *testing.T) {
	if got := nvidiaDiagQuery(nil); !strings.Contains(got, "power.limit") || !strings.Contains(got, "clocks_throttle_reasons.hw_power_brake_slowdown") {
		t.Errorf("nil mask = %q, want all fields under their first name", got)
	}
	// Field 11 (HW Power Brake) answered under its second name: the query
	// must carry the clocks_event_reasons name, not the rejected one.
	mask := make([]int8, len(nvidiaDiagFields))
	for i := range mask {
		mask[i] = -1
	}
	mask[11] = 1
	if got, want := nvidiaDiagQuery(mask), ",clocks_event_reasons.hw_power_brake_slowdown"; got != want {
		t.Errorf("mask = %q, want %q", got, want)
	}
}

func TestParseComputeApps(t *testing.T) {
	reading := parseComputeApps([]byte("100, GPU-uuid-0, 48123\n200, \"GPU-uuid-1, extra\", 3200\n300, GPU-uuid-0, [N/A]\nbad line\n400, GPU-uuid-2, 100"))
	want := []ProcMem{
		{PID: 100, UUID: "GPU-uuid-0", MB: 48123},
		{PID: 200, UUID: "GPU-uuid-1, extra", MB: 3200},
		{PID: 300, UUID: "GPU-uuid-0"},
		{PID: 400, UUID: "GPU-uuid-2", MB: 100},
	}
	if len(reading) != len(want) {
		t.Fatalf("got %d procs, want %d: %+v", len(reading), len(want), reading)
	}
	for i, proc := range want {
		if reading[i] != proc {
			t.Errorf("proc %d = %+v, want %+v", i, reading[i], proc)
		}
	}
	if parseComputeApps([]byte("")) != nil {
		t.Fatal("empty output should have no procs")
	}
}

func TestGPUProcUtilEnabled(t *testing.T) {
	old := getenv
	defer func() { getenv = old }()
	getenv = func(string) string { return "" }
	if gpuProcUtilEnabled() {
		t.Fatal("default should be off")
	}
	for _, value := range []string{"1", "true", "ON", "Yes"} {
		getenv = func(string) string { return value }
		if !gpuProcUtilEnabled() {
			t.Errorf("%q should enable the pmon query", value)
		}
	}
	getenv = func(string) string { return "0" }
	if gpuProcUtilEnabled() {
		t.Error(`"0" should not enable the pmon query`)
	}
}

func TestParsePmon(t *testing.T) {
	out := []byte("# gpu   pid   type    sm    mem    enc    dec\n" +
		"# Idx     #  Cgmt     %      %      %      %\n" +
		"    0   27182     C    93     41     -      -\n" +
		"    0   27551     C     -      -     -      -\n" +
		"garbage line\n" +
		"    1   27182     C    12      3     50     25\n")
	utils := parsePmon(out)
	if len(utils) != 3 {
		t.Fatalf("got %d utils, want 3: %+v", len(utils), utils)
	}
	if utils[0].GPU != 0 || utils[0].PID != 27182 || *utils[0].SM != 93 || utils[0].Enc != nil || utils[0].Dec != nil {
		t.Errorf("proc 27182 on gpu 0 = %+v", utils[0])
	}
	if utils[1].PID != 27551 || utils[1].SM != nil || utils[1].Enc != nil || utils[1].Dec != nil {
		t.Errorf("idle proc = %+v, want all engines nil", utils[1])
	}
	if utils[2].GPU != 1 || *utils[2].SM != 12 || *utils[2].Enc != 50 || *utils[2].Dec != 25 {
		t.Errorf("proc 27182 on gpu 1 = %+v", utils[2])
	}
	if parsePmon([]byte("")) != nil {
		t.Fatal("empty output should have no utils")
	}
}

func TestLatestReturnsZeroWhenStale(t *testing.T) {
	s := NewSamplerFunc(time.Second, func() Reading {
		return Reading{Util: 50, Temp: 60, Power: 300, Clock: 1900, GPUs: []sample.GPUStat{{Vendor: "nvidia", Index: 0}}}
	})
	if r := s.Latest(time.Now()); r.Util != 0 {
		t.Fatalf("util before first sample = %v, want 0", r.Util)
	}
	s.Sample()
	r := s.Latest(time.Now())
	if r.Util != 50 || r.Temp != 60 || r.Power != 300 || r.Clock != 1900 {
		t.Fatalf("got %+v", r)
	}
	if len(r.GPUs) != 1 || r.GPUs[0].Index != 0 {
		t.Fatalf("gpus = %+v", r.GPUs)
	}
	if r := s.Latest(time.Now().Add(s.StaleAfter() + time.Second)); r.Util != 0 || len(r.GPUs) != 0 {
		t.Fatalf("stale reading = %+v, want empty", r)
	}
}

func TestRunStopsWithContext(t *testing.T) {
	s := NewSamplerFunc(time.Second, func() Reading { return Reading{Util: 1, Temp: 1, Power: 1, Clock: 1} })
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		s.Run(ctx)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop")
	}
}
