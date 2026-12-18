package poller

import (
	"testing"

	"github.com/awlx/vllm-dashboard/internal/collect/gpu"
	"github.com/awlx/vllm-dashboard/internal/collect/process"
	"github.com/awlx/vllm-dashboard/internal/sample"
)

func TestAttributeGPUModels(t *testing.T) {
	reading := gpu.Reading{
		GPUs:  []sample.GPUStat{{Index: 0, UUID: "GPU-a"}, {Index: 1, UUID: "GPU-b"}},
		Procs: []gpu.ProcMem{{PID: 1, UUID: "GPU-a", MB: 100}, {PID: 2, UUID: "GPU-a", MB: 50}, {PID: 3, UUID: "GPU-b", MB: 75}, {PID: 4, UUID: "GPU-unknown", MB: 10}},
	}
	keys := map[int]string{1: "model-a", 2: "model-a", 3: process.OtherModel, 4: process.OtherModel}
	got := attributeGPUModels(reading, keys)
	want := []sample.GPUModelMem{
		{GPU: 0, Model: "model-a", MB: 150},
		{GPU: 1, Model: process.OtherModel, MB: 75},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for i, mem := range want {
		if got[i] != mem {
			t.Errorf("entry %d = %+v, want %+v", i, got[i], mem)
		}
	}
	if attributeGPUModels(gpu.Reading{}, nil) != nil {
		t.Fatal("empty reading should have no model memory")
	}
}

func TestSharedModelMemory(t *testing.T) {
	reading := gpu.Reading{
		GPUs: []sample.GPUStat{{Name: "NVIDIA GB10", UUID: "GPU-a"}},
		Procs: []gpu.ProcMem{
			{PID: 7, UUID: "GPU-a", MB: 14000},
			{PID: 7, UUID: "GPU-a", MB: 4000},
			{PID: 8, UUID: "GPU-a", MB: 100},
		},
	}
	keys := map[int]string{7: "model", 8: process.OtherModel}
	calls := 0
	read := func(pid int) (float64, error) {
		calls++
		return 90000, nil
	}
	got := modelMemory(reading, keys, read)
	if calls != 1 || got[0].MB != 18000 || got[0].AnonMB != 90000 || got[1].AnonMB != 0 {
		t.Fatalf("calls=%d, memory=%+v", calls, got)
	}
	reading.GPUs[0].VRAMTotalMB = 24000
	if got := modelMemory(reading, keys, read); calls != 1 || got[0].AnonMB != 0 {
		t.Fatalf("unexpected host memory on dedicated GPU: %+v", got)
	}
}

func TestAttributeGPUProcs(t *testing.T) {
	sm := 93.0
	reading := gpu.Reading{
		GPUs: []sample.GPUStat{{Index: 0, UUID: "GPU-a"}, {Index: 1, UUID: "GPU-b"}},
		Procs: []gpu.ProcMem{
			{PID: 2, UUID: "GPU-a", Name: "vllm", MB: 50, SM: &sm},
			{PID: 1, UUID: "GPU-a", Name: "worker", MB: 100},
			{PID: 4, UUID: "GPU-unknown", MB: 10},
		},
	}
	got := attributeGPUProcs(reading)
	want := []sample.GPUProc{
		// Sorted by GPU, then by VRAM; the unknown GPU drops out.
		{GPU: 0, PID: 1, Name: "worker", MB: 100},
		{GPU: 0, PID: 2, Name: "vllm", MB: 50, SM: &sm},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i].GPU != want[i].GPU || got[i].PID != want[i].PID || got[i].Name != want[i].Name || got[i].MB != want[i].MB {
			t.Errorf("entry %d = %+v, want %+v", i, got[i], want[i])
		}
		if (got[i].SM == nil) != (want[i].SM == nil) || (got[i].SM != nil && *got[i].SM != *want[i].SM) {
			t.Errorf("entry %d SM = %v, want %v", i, got[i].SM, want[i].SM)
		}
	}
	if attributeGPUProcs(gpu.Reading{}) != nil {
		t.Fatal("empty reading should have no procs")
	}
}
