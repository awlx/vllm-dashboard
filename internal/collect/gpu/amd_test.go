package gpu

import (
	"math"
	"testing"

	"github.com/awlx/vllm-dashboard/internal/sample"
)

// Fixtures follow the amd-smi metric JSON layout of each ROCm release.
const amdSMIROCm7MultiGPU = `{
    "gpu_data": [
        {
            "gpu": 0,
            "usage": {"gfx_activity": {"value": 87, "unit": "%"}, "umc_activity": {"value": 40, "unit": "%"}, "mm_activity": "N/A", "vcn_activity": ["N/A", "N/A", "N/A", "N/A"], "jpeg_activity": ["N/A"], "gfx_busy_inst": "N/A", "jpeg_busy": "N/A", "vcn_busy": "N/A"},
            "power": {"socket_power": {"value": 612, "unit": "W"}, "gfx_voltage": "N/A", "soc_voltage": "N/A", "mem_voltage": "N/A", "throttle_status": "UNTHROTTLED", "power_management": "ENABLED"},
            "clock": {"gfx_0": {"clk": {"value": 2100, "unit": "MHz"}, "min_clk": {"value": 500, "unit": "MHz"}, "max_clk": {"value": 2100, "unit": "MHz"}, "clk_locked": "DISABLED", "deep_sleep": "DISABLED"}, "gfx_1": {"clk": "N/A", "min_clk": "N/A", "max_clk": "N/A", "clk_locked": "N/A", "deep_sleep": "N/A"}, "mem_0": {"clk": {"value": 1300, "unit": "MHz"}, "min_clk": "N/A", "max_clk": "N/A", "clk_locked": "N/A", "deep_sleep": "N/A"}},
            "temperature": {"edge": "N/A", "hotspot": {"value": 71, "unit": "C"}, "mem": {"value": 60, "unit": "C"}}
        },
        {
            "gpu": 1,
            "usage": {"gfx_activity": {"value": 13, "unit": "%"}, "umc_activity": {"value": 2, "unit": "%"}, "mm_activity": "N/A"},
            "power": {"socket_power": "N/A", "gfx_voltage": "N/A", "soc_voltage": "N/A", "mem_voltage": "N/A", "throttle_status": "N/A", "power_management": "ENABLED"},
            "clock": {"gfx_0": {"clk": {"value": 1900, "unit": "MHz"}, "min_clk": "N/A", "max_clk": "N/A", "clk_locked": "N/A", "deep_sleep": "N/A"}},
            "temperature": {"edge": "N/A", "hotspot": {"value": 49, "unit": "C"}, "mem": {"value": 45, "unit": "C"}}
        }
    ]
}`

const amdSMIROCm6Array = `[
    {
        "gpu": 0,
        "usage": {"gfx_activity": {"value": 50, "unit": "%"}, "umc_activity": {"value": 10, "unit": "%"}, "mm_activity": "N/A"},
        "power": {"socket_power": {"value": 200, "unit": "W"}, "gfx_voltage": {"value": 900, "unit": "mV"}, "soc_voltage": "N/A", "mem_voltage": "N/A", "power_management": "ENABLED", "throttle_status": "UNTHROTTLED"},
        "clock": {"gfx_0": {"clk": {"value": 1800, "unit": "MHz"}, "min_clk": {"value": 500, "unit": "MHz"}, "max_clk": {"value": 2500, "unit": "MHz"}, "clk_locked": "DISABLED", "deep_sleep": "DISABLED"}},
        "temperature": {"edge": {"value": 55, "unit": "C"}, "hotspot": {"value": 65, "unit": "C"}, "mem": {"value": 60, "unit": "C"}}
    }
]`

const amdSMIROCm61Array = `[
    {
        "gpu": 0,
        "usage": {"gfx_activity": {"value": 30, "unit": "%"}, "umc_activity": {"value": 5, "unit": "%"}, "mm_activity": "N/A"},
        "power": {"socket_power": {"value": 150, "unit": "W"}, "gfx_voltage": "N/A", "soc_voltage": "N/A", "mem_voltage": "N/A"},
        "clock": {"gfx": {"clk": {"value": 1500, "unit": "MHz"}, "min_clk": {"value": 500, "unit": "MHz"}, "max_clk": {"value": 2100, "unit": "MHz"}, "sleep_clk": "N/A"}},
        "temperature": {"edge": {"value": 40, "unit": "C"}, "hotspot": {"value": 45, "unit": "C"}, "mem": {"value": 42, "unit": "C"}}
    }
]`

const amdSMIROCm60Array = `[
    {
        "gpu": 0,
        "usage": {"gfx_usage": 25, "mem_usage": 3, "mm_ip_usage": "N/A"},
        "power": {"current_power": 120, "current_gfx_voltage": "N/A", "power_limit": 300},
        "clock": {"gfx": {"cur_clk": 1400, "min_clk": 500, "max_clk": 2100}},
        "temperature": {"edge": 35, "hotspot": 38, "mem": 33}
    }
]`

const amdSMIAllUnavailable = `{"gpu_data": [
    {"gpu": 0, "usage": "N/A",
     "power": {"socket_power": "N/A"},
     "clock": {"gfx_0": {"clk": "N/A"}},
     "temperature": {"edge": "N/A", "hotspot": "N/A", "mem": "N/A"}}
]}`

// Real `amd-smi metric -m --json` output: the mem_usage section carries MB
// values as {"value": ..., "unit": "MB"} objects, and keys that the library
// could not read stay "N/A".
const amdSMIWithMemory = `{
    "gpu_data": [
        {
            "gpu": 0,
            "usage": {"gfx_activity": {"value": 87, "unit": "%"}, "umc_activity": {"value": 40, "unit": "%"}},
            "power": {"socket_power": {"value": 612, "unit": "W"}},
            "clock": {"gfx_0": {"clk": {"value": 2100, "unit": "MHz"}}},
            "temperature": {"edge": "N/A", "hotspot": {"value": 71, "unit": "C"}, "mem": {"value": 60, "unit": "C"}},
            "mem_usage": {"total_vram": {"value": 32768, "unit": "MB"}, "used_vram": {"value": 10240, "unit": "MB"}, "free_vram": {"value": 22528, "unit": "MB"}, "total_visible_vram": "N/A", "used_visible_vram": "N/A", "free_visible_vram": "N/A", "total_gtt": "N/A", "used_gtt": "N/A", "free_gtt": "N/A"}
        },
        {
            "gpu": 1,
            "usage": {"gfx_activity": {"value": 13, "unit": "%"}, "umc_activity": "N/A"},
            "power": {"socket_power": "N/A"},
            "clock": {"gfx_0": {"clk": "N/A"}},
            "temperature": {"edge": "N/A", "hotspot": "N/A", "mem": "N/A"},
            "mem_usage": {"total_vram": "N/A", "used_vram": "N/A", "free_vram": "N/A", "total_visible_vram": "N/A", "used_visible_vram": "N/A", "free_visible_vram": "N/A", "total_gtt": "N/A", "used_gtt": "N/A", "free_gtt": "N/A"}
        }
    ]
}`

// ROCm 6.x emits the same mem_usage section in the top-level array.
const amdSMIROCm6WithMemory = `[
    {
        "gpu": 0,
        "usage": {"gfx_activity": {"value": 50, "unit": "%"}, "umc_activity": {"value": 10, "unit": "%"}},
        "power": {"socket_power": {"value": 200, "unit": "W"}},
        "clock": {"gfx_0": {"clk": {"value": 1800, "unit": "MHz"}}},
        "temperature": {"edge": {"value": 55, "unit": "C"}},
        "mem_usage": {"total_vram": {"value": 81920, "unit": "MB"}, "used_vram": {"value": 51200, "unit": "MB"}, "free_vram": {"value": 30720, "unit": "MB"}, "total_gtt": "N/A", "used_gtt": "N/A", "free_gtt": "N/A"}
    }
]`

func TestParseAMDSMIMetrics(t *testing.T) {
	cases := []struct {
		name                     string
		in                       string
		util, temp, power, clock float64
	}{
		{"rocm7 wrapper with N/A and hotspot fallback", amdSMIROCm7MultiGPU, 50, 60, 612, 2000},
		{"rocm6.2+ top-level array", amdSMIROCm6Array, 50, 55, 200, 1800},
		{"rocm6.1 gfx clock key", amdSMIROCm61Array, 30, 40, 150, 1500},
		{"rocm6.0 plain numbers and old keys", amdSMIROCm60Array, 25, 35, 120, 1400},
		{"numeric strings", `[{"usage": {"gfx_activity": {"value": "12.5"}}, "temperature": {"junction": "70"}, "power": {"socket_power": " 80 "}, "clock": {"gfx_0": {"clk": "1000"}}}]`, 12.5, 70, 80, 1000},
		{"all values unavailable", amdSMIAllUnavailable, 0, 0, 0, 0},
		{"NaN string is ignored", `[{"usage": {"gfx_activity": "NaN"}}]`, 0, 0, 0, 0},
		{"empty gpu list", `{"gpu_data": []}`, 0, 0, 0, 0},
		{"unknown wrapper", `{"cpu_data": []}`, 0, 0, 0, 0},
		{"invalid JSON", `not json`, 0, 0, 0, 0},
		{"empty output", ``, 0, 0, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reading := parseAMDSMIMetrics([]byte(tc.in))
			got := []float64{reading.Util, reading.Temp, reading.Power, reading.Clock}
			want := []float64{tc.util, tc.temp, tc.power, tc.clock}
			for i, name := range []string{"util", "temp", "power", "clock"} {
				if math.Abs(got[i]-want[i]) > 1e-9 {
					t.Errorf("%s = %v, want %v", name, got[i], want[i])
				}
			}
		})
	}
}

func TestParseAMDSMIMemory(t *testing.T) {
	reading := parseAMDSMIMetrics([]byte(amdSMIWithMemory))
	if len(reading.GPUs) != 2 {
		t.Fatalf("got %d GPUs, want 2: %+v", len(reading.GPUs), reading.GPUs)
	}
	first := reading.GPUs[0]
	want := sample.GPUStat{Index: 0, VRAMUsedMB: 10240, VRAMTotalMB: 32768, UtilPct: 87, MemUtilPct: 40, TempC: 71, PowerW: 612, ClockMHz: 2100}
	if first != want {
		t.Errorf("GPU 0 = %+v, want %+v", first, want)
	}
	second := reading.GPUs[1]
	if second.Index != 1 || second.VRAMUsedMB != 0 || second.VRAMTotalMB != 0 || second.MemUtilPct != 0 {
		t.Errorf("GPU 1 = %+v, want N/A fields zero", second)
	}

	rocm6 := parseAMDSMIMetrics([]byte(amdSMIROCm6WithMemory))
	if len(rocm6.GPUs) != 1 {
		t.Fatalf("got %d GPUs, want 1: %+v", len(rocm6.GPUs), rocm6.GPUs)
	}
	want6 := sample.GPUStat{Index: 0, VRAMUsedMB: 51200, VRAMTotalMB: 81920, UtilPct: 50, MemUtilPct: 10, TempC: 55, PowerW: 200, ClockMHz: 1800}
	if rocm6.GPUs[0] != want6 {
		t.Errorf("ROCm 6 GPU 0 = %+v, want %+v", rocm6.GPUs[0], want6)
	}
}
