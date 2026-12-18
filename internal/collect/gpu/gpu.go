// Package gpu reads per-GPU and aggregate GPU data from nvidia-smi or amd-smi.
package gpu

import (
	"bytes"
	"encoding/csv"
	"iter"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/awlx/vllm-dashboard/internal/sample"
)

// Reading is one snapshot of all GPUs of the host. Util, Temp, and Clock are
// the average over the GPUs that report them. Power is the sum. Procs lists
// the per-process GPU memory of nvidia hosts.
type Reading struct {
	GPUs  []sample.GPUStat
	Procs []ProcMem
	Util  float64
	Temp  float64
	Power float64
	Clock float64
}

// ProcMem is the state of one process that holds a CUDA context on one GPU,
// identified by the GPU's UUID: the VRAM it holds, its command name from
// /proc, and the engine utilization pmon reports. The utilization is nil
// when pmon did not report the process or the engine.
type ProcMem struct {
	PID  int
	UUID string
	Name string
	MB   float64
	SM   *float64
	Enc  *float64
	Dec  *float64
}

// Scrape returns the state of all GPUs, reading nvidia-smi, or amd-smi if
// nvidia-smi reports no GPUs.
func Scrape() Reading {
	if reading := scrapeNvidia(); len(reading.GPUs) > 0 {
		return reading
	}
	return scrapeAMD()
}

// nvidiaCoreFields are the fields every driver reports. The diagnostic
// fields of nvidiaDiagFields follow them in the query when the driver
// accepts them.
const nvidiaCoreFields = "index,uuid,name,memory.used,memory.total,utilization.gpu,utilization.memory,temperature.gpu,power.draw,clocks.current.graphics"

func scrapeNvidia() Reading {
	nvidiaDiag.Do(probeNvidiaDiagnostics)
	out, err := commandOutput("nvidia-smi", "--query-gpu="+nvidiaCoreFields+nvidiaDiagQuery(nvidiaDiag.mask),
		"--format=csv,noheader,nounits")
	if err != nil {
		// The probed query must work; should nvidia-smi still fail, retry
		// with the core fields so that the GPU data survives.
		out, err = commandOutput("nvidia-smi", "--query-gpu="+nvidiaCoreFields,
			"--format=csv,noheader,nounits")
		if err != nil {
			return Reading{}
		}
	}
	reading := parseNvidiaSMI(out)
	if apps, err := commandOutput("nvidia-smi",
		"--query-compute-apps=pid,gpu_uuid,used_memory",
		"--format=csv,noheader,nounits"); err == nil {
		reading.Procs = parseComputeApps(apps)
		attachProcDetails(&reading)
	}
	return reading
}

// attachProcDetails enriches the processes of a reading with the command
// name from /proc and, when opted in, the engine utilization of pmon.
// Neither is essential: a process without them keeps its memory. pmon runs
// on the same trigger as the other GPU queries, so the utilization is as
// fresh as the rest.
func attachProcDetails(reading *Reading) {
	for i := range reading.Procs {
		reading.Procs[i].Name = procCmdName(reading.Procs[i].PID)
	}
	if !gpuProcUtilEnabled() {
		return
	}
	// pmon reports GPU indices, the process list GPU UUIDs.
	uuidOf := make(map[int]string, len(reading.GPUs))
	for _, gpu := range reading.GPUs {
		uuidOf[gpu.Index] = gpu.UUID
	}
	byProc := map[[2]string]ProcUtil{}
	for _, util := range pmonUtils() {
		byProc[[2]string{uuidOf[util.GPU], strconv.Itoa(util.PID)}] = util
	}
	for i := range reading.Procs {
		key := [2]string{reading.Procs[i].UUID, strconv.Itoa(reading.Procs[i].PID)}
		if util, ok := byProc[key]; ok {
			reading.Procs[i].SM, reading.Procs[i].Enc, reading.Procs[i].Dec = util.SM, util.Enc, util.Dec
		}
	}
}

// gpuProcUtilEnv opts into the per-process engine utilization. pmon spawns
// a full driver client on every GPU poll, so the query stays off unless
// VLLM_DASHBOARD_GPU_PROC_UTIL asks for it.
const gpuProcUtilEnv = "VLLM_DASHBOARD_GPU_PROC_UTIL"

// getenv is a variable so that tests can replace it.
var getenv = os.Getenv

func gpuProcUtilEnabled() bool {
	switch strings.ToLower(getenv(gpuProcUtilEnv)) {
	case "1", "true", "on", "yes":
		return true
	}
	return false
}

// pmonUtils returns the process utilization of `nvidia-smi pmon -s u`.
func pmonUtils() []ProcUtil {
	out, err := commandOutput("nvidia-smi", "pmon", "-s", "u", "-c", "1")
	if err != nil {
		return nil
	}
	return parsePmon(out)
}

// ProcUtil is the engine utilization pmon reports for one process on one
// GPU: SM execution, encoder, and decoder percent. A nil engine means the
// process did not use it, or the driver has no such engine.
type ProcUtil struct {
	GPU int
	PID int
	SM  *float64
	Enc *float64
	Dec *float64
}

// parsePmon reads the process table of "nvidia-smi pmon -s u". The comment
// headers name the columns, so the parser finds them by name instead of by
// position. Engines the driver does not have report "-".
func parsePmon(out []byte) []ProcUtil {
	var utils []ProcUtil
	colGPU, colPID, colSM, colEnc, colDec := -1, -1, -1, -1, -1
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			for i, token := range strings.Fields(strings.TrimPrefix(line, "#")) {
				switch strings.ToLower(token) {
				case "gpu":
					colGPU = i
				case "pid":
					colPID = i
				case "sm":
					colSM = i
				case "enc":
					colEnc = i
				case "dec":
					colDec = i
				}
			}
			continue
		}
		if colPID < 0 {
			continue
		}
		fields := strings.Fields(line)
		gpu, okGPU := pmonInt(fields, colGPU)
		pid, okPID := pmonInt(fields, colPID)
		if !okGPU || !okPID || pid <= 0 {
			continue
		}
		utils = append(utils, ProcUtil{
			GPU: gpu, PID: pid,
			SM: pmonField(fields, colSM), Enc: pmonField(fields, colEnc), Dec: pmonField(fields, colDec),
		})
	}
	return utils
}

func pmonInt(fields []string, col int) (int, bool) {
	if col < 0 || col >= len(fields) {
		return 0, false
	}
	v, err := strconv.Atoi(fields[col])
	return v, err == nil
}

func pmonField(fields []string, col int) *float64 {
	if col < 0 || col >= len(fields) {
		return nil
	}
	if v := fields[col]; v != "-" && v != "N/A" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return &f
		}
	}
	return nil
}

// procCmdName is the display name of a process: the base name of the first
// command line argument. A "python3 -m <module>" process reports the module
// instead of the interpreter, which tells vLLM servers apart from other
// python workloads.
func procCmdName(pid int) string {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		return ""
	}
	var args []string
	for _, arg := range strings.Split(string(data), "\x00") {
		if arg = strings.TrimSpace(arg); arg != "" {
			args = append(args, arg)
		}
	}
	if len(args) == 0 {
		return ""
	}
	name := args[0]
	if slash := strings.LastIndexByte(name, '/'); slash >= 0 {
		name = name[slash+1:]
	}
	if len(args) >= 3 && args[1] == "-m" && strings.HasPrefix(name, "python") {
		return args[2]
	}
	return name
}

const (
	nvidiaIndex = iota
	nvidiaUUID
	nvidiaName
	nvidiaMemUsed
	nvidiaMemTotal
	nvidiaUtil
	nvidiaMemUtil
	nvidiaTemp
	nvidiaPower
	nvidiaClock
	// nvidiaCoreCount is the number of fields of the core query. The
	// diagnostic columns of the extended query start there.
	nvidiaCoreCount
)

// nvidiaDiagField is one diagnostic field of the extended query: the names
// nvidia-smi may know it under and the way the field fills the GPUStat.
// Drivers renamed some fields across versions, so the names are the candidates
// the probe tries in order. The fields are queried and parsed in this order.
type nvidiaDiagField struct {
	names []string
	apply func(gpu *sample.GPUStat, value string)
}

var nvidiaDiagFields = []nvidiaDiagField{
	{[]string{"power.limit"}, func(gpu *sample.GPUStat, value string) {
		if v, ok := nvidiaField(value); ok {
			gpu.PowerLimitW = v
		}
	}},
	{[]string{"clocks.current.memory"}, func(gpu *sample.GPUStat, value string) {
		if v, ok := nvidiaField(value); ok {
			gpu.MemClockMHz = v
		}
	}},
	{[]string{"fan.speed"}, func(gpu *sample.GPUStat, value string) {
		if v, ok := nvidiaField(value); ok {
			gpu.FanPct = v
		}
	}},
	// Recent drivers deprecated pcie.link.gen.current in favour of the
	// identically valued pcie.link.gen.gpucurrent; both are candidates.
	{[]string{"pcie.link.gen.current", "pcie.link.gen.gpucurrent"}, func(gpu *sample.GPUStat, value string) {
		if v, ok := nvidiaField(value); ok {
			gpu.PCIEGenCur = int(v)
		}
	}},
	{[]string{"pcie.link.gen.max"}, func(gpu *sample.GPUStat, value string) {
		if v, ok := nvidiaField(value); ok {
			gpu.PCIEGenMax = int(v)
		}
	}},
	{[]string{"pcie.link.width.current"}, func(gpu *sample.GPUStat, value string) {
		if v, ok := nvidiaField(value); ok {
			gpu.PCIELaneCur = int(v)
		}
	}},
	{[]string{"pcie.link.width.max"}, func(gpu *sample.GPUStat, value string) {
		if v, ok := nvidiaField(value); ok {
			gpu.PCIELaneMax = int(v)
		}
	}},
	// Driver 555 renamed the reason family from clocks_throttle_reasons to
	// clocks_event_reasons and kept the old names as query aliases, so every
	// reason carries both names for the probe. The power brake reason was
	// always hw_power_brake_slowdown in nvidia-smi — only the DCGM constant
	// drops the suffix. There is no thermal brake reason: the thermal
	// reasons are the sw/hw thermal slowdowns above.
	nvidiaThrottleField([]string{"clocks_throttle_reasons.sw_power_cap", "clocks_event_reasons.sw_power_cap"}, "SW Power Cap"),
	nvidiaThrottleField([]string{"clocks_throttle_reasons.hw_slowdown", "clocks_event_reasons.hw_slowdown"}, "HW Slowdown"),
	nvidiaThrottleField([]string{"clocks_throttle_reasons.sw_thermal_slowdown", "clocks_event_reasons.sw_thermal_slowdown"}, "SW Thermal Slowdown"),
	nvidiaThrottleField([]string{"clocks_throttle_reasons.hw_thermal_slowdown", "clocks_event_reasons.hw_thermal_slowdown"}, "HW Thermal Slowdown"),
	nvidiaThrottleField([]string{"clocks_throttle_reasons.hw_power_brake_slowdown", "clocks_event_reasons.hw_power_brake_slowdown"}, "HW Power Brake"),
}

// nvidiaThrottleField builds the definition of one clock-throttle reason.
// nvidia-smi reports each reason as "Active" or "Not Active". GPU idle stays
// out of the list: a server between requests is idle by design and must not
// look like a problem.
func nvidiaThrottleField(names []string, reason string) nvidiaDiagField {
	return nvidiaDiagField{names: names, apply: func(gpu *sample.GPUStat, value string) {
		if strings.EqualFold(strings.TrimSpace(value), "Active") {
			gpu.Throttle = append(gpu.Throttle, reason)
		}
	}}
}

// nvidiaDiag caches which diagnostic fields the driver accepts: one entry
// per field holding the index of the accepted candidate name, or -1 when no
// candidate works. The probe runs once, on the first scrape. A nil mask means
// "all fields supported under their first name", which is also what the
// parser assumes before any probe ran.
var nvidiaDiag struct {
	sync.Once
	mask []int8
}

// probeNvidiaDiagnostics finds the diagnostic fields the driver accepts.
// The fast path asks for all of them under their first name in one query;
// when the driver rejects the query, every field is asked on its own and
// under each of its candidate names, so that a host keeps whatever
// diagnostics it can report under whatever name its driver knows. The
// fields no candidate answers are logged once. A host without a working
// nvidia-smi — an AMD box, or a driver too old for the core query — has
// nothing to probe and stays quiet.
func probeNvidiaDiagnostics() {
	if _, err := commandOutput("nvidia-smi", "--query-gpu="+nvidiaCoreFields+nvidiaDiagQuery(nil),
		"--format=csv,noheader,nounits"); err == nil {
		return
	}
	if _, err := commandOutput("nvidia-smi", "--query-gpu="+nvidiaCoreFields,
		"--format=csv,noheader,nounits"); err != nil {
		return
	}
	mask := make([]int8, len(nvidiaDiagFields))
	var missing []string
	for i, field := range nvidiaDiagFields {
		mask[i] = -1
		for j, name := range field.names {
			if _, err := commandOutput("nvidia-smi", "--query-gpu="+name,
				"--format=csv,noheader,nounits"); err == nil {
				mask[i] = int8(j)
				break
			}
		}
		if mask[i] < 0 {
			missing = append(missing, field.names[0])
		}
	}
	nvidiaDiag.mask = mask
	log.Printf("gpu: nvidia-smi rejects the diagnostic fields %s; they stay out of the GPU query",
		strings.Join(missing, ", "))
}

// nvidiaDiagQuery returns the diagnostic part of the query, led by a comma,
// with the accepted name of every field the mask keeps. A nil mask selects
// all fields under their first name.
func nvidiaDiagQuery(mask []int8) string {
	var names []string
	for i, field := range nvidiaDiagFields {
		j := 0
		if mask != nil {
			if mask[i] < 0 {
				continue
			}
			j = int(mask[i])
		}
		names = append(names, field.names[j])
	}
	if len(names) == 0 {
		return ""
	}
	return "," + strings.Join(names, ",")
}

// parseNvidiaSMI reads one CSV line per GPU. Fields that contain a comma are
// double-quoted by nvidia-smi, so the lines are read with a CSV reader
// instead of a plain split. Utilization, temperature, and clock are averaged
// over the GPUs that report them. Power is summed. Values such as "[N/A]"
// are skipped. Lines of the core query carry nvidiaCoreCount fields only;
// the diagnostic fields are parsed when they are present.
func parseNvidiaSMI(out []byte) Reading {
	reading := Reading{}
	// Sums and counts of the fields that are averaged into the aggregate
	// reading. Power is added directly.
	var utilSum, tempSum, clockSum float64
	var utilN, tempN, clockN int
	for fields := range csvLines(out) {
		if len(fields) < nvidiaCoreCount {
			continue
		}
		gpu := sample.GPUStat{
			UUID:   strings.TrimSpace(fields[nvidiaUUID]),
			Name:   strings.TrimSpace(fields[nvidiaName]),
			Vendor: "nvidia",
		}
		if index, err := strconv.Atoi(strings.TrimSpace(fields[nvidiaIndex])); err == nil {
			gpu.Index = index
		}
		if v, ok := nvidiaField(fields[nvidiaMemUsed]); ok {
			gpu.VRAMUsedMB = v
		}
		if v, ok := nvidiaField(fields[nvidiaMemTotal]); ok {
			gpu.VRAMTotalMB = v
		}
		if v, ok := nvidiaField(fields[nvidiaUtil]); ok {
			gpu.UtilPct = v
			utilSum += v
			utilN++
		}
		if v, ok := nvidiaField(fields[nvidiaMemUtil]); ok {
			gpu.MemUtilPct = v
		} else {
			gpu.MemUtilUnavailable = true
		}
		if v, ok := nvidiaField(fields[nvidiaTemp]); ok {
			gpu.TempC = v
			tempSum += v
			tempN++
		}
		if v, ok := nvidiaField(fields[nvidiaPower]); ok {
			gpu.PowerW = v
			reading.Power += v
		}
		if v, ok := nvidiaField(fields[nvidiaClock]); ok {
			gpu.ClockMHz = v
			clockSum += v
			clockN++
		}
		parseNvidiaDiagnostics(&gpu, fields)
		reading.GPUs = append(reading.GPUs, gpu)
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

// parseNvidiaDiagnostics fills the diagnostic fields of gpu from the CSV
// columns that follow the core fields. The columns carry the fields that
// nvidiaDiagQuery requested, in the order of nvidiaDiagFields; the parser
// consumes them in the same order. Fields the probe rejected carry no column
// and are skipped; before the probe ran, the mask is nil and the parser
// reads the full extended layout.
func parseNvidiaDiagnostics(gpu *sample.GPUStat, fields []string) {
	col := nvidiaCoreCount
	for i, field := range nvidiaDiagFields {
		if nvidiaDiag.mask != nil && nvidiaDiag.mask[i] < 0 {
			continue
		}
		if col >= len(fields) {
			break
		}
		field.apply(gpu, fields[col])
		col++
	}
}

// parseComputeApps reads one "pid, gpu_uuid, used_memory" line per process
// that holds a CUDA context on a GPU. Quoted fields are handled like in
// parseNvidiaSMI.
func parseComputeApps(out []byte) []ProcMem {
	var procs []ProcMem
	for fields := range csvLines(out) {
		if len(fields) < 3 {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSpace(fields[0]))
		if err != nil || pid <= 0 {
			continue
		}
		proc := ProcMem{PID: pid, UUID: strings.TrimSpace(fields[1])}
		if v, ok := nvidiaField(fields[2]); ok {
			proc.MB = v
		}
		procs = append(procs, proc)
	}
	return procs
}

// csvLines splits tool output into CSV records, honoring double quotes so
// that fields containing commas stay intact. nvidia-smi quotes such fields
// since driver 396.
func csvLines(out []byte) iter.Seq[[]string] {
	reader := csv.NewReader(bytes.NewReader(out))
	reader.FieldsPerRecord = -1
	reader.TrimLeadingSpace = true
	reader.LazyQuotes = true
	return func(yield func([]string) bool) {
		for {
			fields, err := reader.Read()
			if err != nil {
				return
			}
			if !yield(fields) {
				return
			}
		}
	}
}

// nvidiaField parses one CSV field. Empty values and markers such as "[N/A]"
// are reported as missing.
func nvidiaField(value string) (float64, bool) {
	value = strings.TrimSpace(value)
	if value == "" || strings.HasPrefix(value, "[") || strings.EqualFold(value, "N/A") {
		return 0, false
	}
	number, err := strconv.ParseFloat(value, 64)
	if err != nil || number != number || number < 0 {
		return 0, false
	}
	return number, true
}
