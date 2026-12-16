package gpu

import (
	"context"
	"encoding/json"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/awlx/vllm-dashboard/internal/sample"
)

// commandTimeout bounds GPU tool calls so that a slow or hung tool cannot
// stall the poll loop. amd-smi is a Python tool and often needs more than 1s.
const commandTimeout = 5 * time.Second

func commandOutput(name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	return exec.CommandContext(ctx, name, args...).Output()
}

func scrapeAMD() Reading {
	out, err := commandOutput("amd-smi", "metric", "--usage", "--temp", "--power", "--clock", "-m", "--json")
	if err != nil {
		return Reading{}
	}
	reading := parseAMDSMIMetrics(out)
	if len(reading.GPUs) > 0 {
		applyAMDPowerLimits(&reading, amdPowerLimits())
	}
	return reading
}

// parseAMDSMIMetrics reads `amd-smi metric --json` output. It accepts the
// {"gpu_data": [...]} wrapper (ROCm 7.0 and newer) and the top-level array
// (ROCm 6.x). Values can be numbers, numeric strings, {"value": ...} objects,
// or "N/A". Utilization, temperature, and clock are averaged over the GPUs
// that report them. Power is summed. The VRAM section only appears when
// amd-smi metric runs with the --mem-usage flag, and reports MB under
// mem_usage.used_vram and mem_usage.total_vram. No amd-smi release carries
// the power limit in the metric output; applyAMDPowerLimits fills it from
// `amd-smi static --limit`.
func parseAMDSMIMetrics(out []byte) Reading {
	reading := Reading{}
	gpus := amdSMIGPUs(out)
	var utilSum, tempSum, clockSum float64
	var utilN, tempN, clockN int
	for _, gpu := range gpus {
		stat := sample.GPUStat{Vendor: "amd"}
		if v, ok := firstAMDValue(gpu, []string{"gpu"}); ok {
			stat.Index = int(v)
		}
		if v, ok := firstAMDValue(gpu,
			[]string{"usage", "gfx_activity"},
			[]string{"usage", "gfx_usage"}); ok {
			stat.UtilPct = v
			utilSum += v
			utilN++
		}
		if v, ok := firstAMDValue(gpu,
			[]string{"usage", "umc_activity"},
			[]string{"usage", "mem_usage"}); ok {
			stat.MemUtilPct = v
		}
		if v, ok := firstAMDValue(gpu,
			[]string{"temperature", "edge"},
			[]string{"temperature", "hotspot"},
			[]string{"temperature", "junction"}); ok {
			stat.TempC = v
			tempSum += v
			tempN++
		}
		if v, ok := firstAMDValue(gpu,
			[]string{"power", "socket_power"},
			[]string{"power", "current_power"}); ok {
			stat.PowerW = v
			reading.Power += v
		}
		if status, ok := firstAMDString(gpu, []string{"power", "throttle_status"}); ok &&
			amdThrottled(status) {
			// amd-smi reports no per-reason breakdown, only the state.
			stat.Throttle = []string{"Throttled"}
		}
		if v, ok := firstAMDValue(gpu,
			[]string{"clock", "gfx_0", "clk"},
			[]string{"clock", "gfx", "clk"},
			[]string{"clock", "gfx", "cur_clk"}); ok {
			stat.ClockMHz = v
			clockSum += v
			clockN++
		}
		if v, ok := firstAMDValue(gpu,
			[]string{"mem_usage", "used_vram"}); ok {
			stat.VRAMUsedMB = v
		}
		if v, ok := firstAMDValue(gpu,
			[]string{"mem_usage", "total_vram"}); ok {
			stat.VRAMTotalMB = v
		}
		reading.GPUs = append(reading.GPUs, stat)
	}
	if utilN > 0 {
		reading.Util = utilSum / float64(utilN)
	}
	if tempN > 0 {
		reading.Temp = tempSum / float64(tempN)
	}
	if clockN > 0 {
		reading.Clock = clockSum / float64(clockN)
	}
	return reading
}

func amdSMIGPUs(out []byte) []map[string]any {
	var root any
	if err := json.Unmarshal(out, &root); err != nil {
		return nil
	}
	var items []any
	switch v := root.(type) {
	case []any:
		items = v
	case map[string]any:
		items, _ = v["gpu_data"].([]any)
	}
	gpus := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if gpu, ok := item.(map[string]any); ok {
			gpus = append(gpus, gpu)
		}
	}
	return gpus
}

// amdNode walks a key path through the parsed JSON and returns the node at
// the path, or nil when the path does not exist.
func amdNode(gpu map[string]any, path []string) any {
	var node any = gpu
	for _, key := range path {
		m, ok := node.(map[string]any)
		if !ok {
			return nil
		}
		node = m[key]
	}
	return node
}

func firstAMDValue(gpu map[string]any, paths ...[]string) (float64, bool) {
	for _, path := range paths {
		if v, ok := amdNumber(amdNode(gpu, path)); ok {
			return v, true
		}
	}
	return 0, false
}

// amdThrottled reports whether a throttle_status value means the GPU is
// throttling. amd-smi emits "THROTTLED", "UNTHROTTLED", or "N/A" on every
// release; any other non-empty state counts as throttling.
func amdThrottled(status string) bool {
	status = strings.TrimSpace(status)
	return status != "" &&
		!strings.EqualFold(status, "UNTHROTTLED") &&
		!strings.EqualFold(status, "N/A")
}

// firstAMDString returns the first path whose node is a string. Status
// values such as throttle_status may also arrive wrapped in a
// {"value": ...} object, like the numeric values.
func firstAMDString(gpu map[string]any, paths ...[]string) (string, bool) {
	for _, path := range paths {
		node := amdNode(gpu, path)
		if m, ok := node.(map[string]any); ok {
			node = m["value"]
		}
		if s, ok := node.(string); ok {
			return s, true
		}
	}
	return "", false
}

func amdNumber(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, !math.IsNaN(x) && !math.IsInf(x, 0)
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil {
			return 0, false
		}
		return amdNumber(f)
	case map[string]any:
		return amdNumber(x["value"])
	}
	return 0, false
}

// amdLimitTTL bounds how long power limits read from `amd-smi static
// --limit` stay valid. The limits change only when an admin reconfigures
// the power cap, so the static query runs once per TTL instead of on every
// poll. A failed query is cached for the same period.
const amdLimitTTL = 10 * time.Minute

var amdLimits struct {
	sync.Mutex
	at     time.Time
	limits map[int]float64
}

// amdPowerLimits returns the power limit in watts of every GPU, read from
// `amd-smi static --limit` and cached for amdLimitTTL.
func amdPowerLimits() map[int]float64 {
	amdLimits.Lock()
	if !amdLimits.at.IsZero() && time.Since(amdLimits.at) < amdLimitTTL {
		limits := amdLimits.limits
		amdLimits.Unlock()
		return limits
	}
	amdLimits.Unlock()
	limits := map[int]float64{}
	if out, err := commandOutput("amd-smi", "static", "--limit", "--json"); err == nil {
		limits = parseAMDPowerLimits(out)
	}
	amdLimits.Lock()
	amdLimits.at = time.Now()
	amdLimits.limits = limits
	amdLimits.Unlock()
	return limits
}

// applyAMDPowerLimits fills the power limit of every GPU the static output
// covers. GPUs without a readable limit stay without one.
func applyAMDPowerLimits(reading *Reading, limits map[int]float64) {
	for i := range reading.GPUs {
		gpu := &reading.GPUs[i]
		if v, ok := limits[gpu.Index]; ok {
			gpu.PowerLimitW = v
		}
	}
}

// parseAMDPowerLimits reads `amd-smi static --limit --json` output and
// returns the power limit in watts of every GPU. Entries without a "gpu"
// key fall back to their position in the output. GPUs without a readable
// positive limit are absent from the map.
func parseAMDPowerLimits(out []byte) map[int]float64 {
	limits := map[int]float64{}
	for i, gpu := range amdSMIGPUs(out) {
		index := i
		if v, ok := firstAMDValue(gpu, []string{"gpu"}); ok {
			index = int(v)
		}
		for _, path := range amdLimitPaths {
			if v, ok := firstAMDValue(gpu, path); ok && v > 0 {
				limits[index] = v
				break
			}
		}
	}
	return limits
}

// amdLimitPaths are the limit locations to try, most specific first: the
// configured cap (socket) before the hardware maximum, the nested sensor
// layout of ROCm 7.1 and newer (limit.ppt0.socket_power_limit) before the
// flat layout of ROCm 6.x and 7.0 (limit.socket_power).
var amdLimitPaths = [][]string{
	{"limit", "ppt0", "socket_power_limit"},
	{"limit", "socket_power"},
	{"limit", "ppt0", "max_power_limit"},
	{"limit", "max_power"},
}
