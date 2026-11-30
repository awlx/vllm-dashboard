// Package process reads vLLM process arguments and systemd unit data.
package process

import (
	"context"
	"encoding/json"
	"net"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/awlx/vllm-dashboard/internal/collect/vllm"
	"github.com/awlx/vllm-dashboard/internal/config"
	"github.com/awlx/vllm-dashboard/internal/discovery"
	"github.com/awlx/vllm-dashboard/internal/sample"
)

// servesVLLMOnPort reports whether args start a vLLM or TensorFold API
// server on port. A shell wrapper and a neighbouring port do not match.
func servesVLLMOnPort(args []string, port string) bool {
	server, ok := discovery.ParseCmdline(args)
	return ok && server.Port == port
}

// procRoot is a variable so that tests can replace it.
var procRoot = "/proc"

// findVLLMPid returns the PID of the API server process of the model. When
// several servers listen on the same port, for example containers that all
// run the default port on this host, the server that serves the model
// wins. If no server matches the model, the lowest PID wins.
func findVLLMPid(model config.Model) (string, error) {
	if model.Port == "" {
		return "", os.ErrNotExist
	}
	var candidates []discovery.Server
	for _, server := range discovery.ScanServers(procRoot) {
		if server.Port == model.Port {
			candidates = append(candidates, server)
		}
	}
	if len(candidates) == 0 {
		return "", os.ErrNotExist
	}
	if len(candidates) > 1 {
		sort.Slice(candidates, func(i, j int) bool { return candidates[i].PID < candidates[j].PID })
		for _, server := range candidates {
			for _, name := range []string{server.ServedName, server.Model} {
				if name == model.Name || name == model.Key {
					return strconv.Itoa(server.PID), nil
				}
			}
		}
	}
	return strconv.Itoa(candidates[0].PID), nil
}

// lookupHostIP resolves host to its IP addresses. It is a variable so that
// tests can replace it.
var lookupHostIP = func(host string) ([]net.IP, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	ips := make([]net.IP, 0, len(addrs))
	for _, addr := range addrs {
		ips = append(ips, addr.IP)
	}
	return ips, nil
}

// localNetworks returns the CIDR of every address of a local interface. It
// is a variable so that tests can replace it.
var localNetworks = func() []*net.IPNet {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var nets []*net.IPNet
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			if ipNet, ok := addr.(*net.IPNet); ok {
				nets = append(nets, ipNet)
			}
		}
	}
	return nets
}

// localHostTTL is how long the result of localHost is kept. The network of
// a deployment does not change between polls.
const localHostTTL = 5 * time.Minute

type localHostEntry struct {
	local   bool
	expires time.Time
}

var (
	localHostMu    sync.Mutex
	localHostCache = map[string]localHostEntry{}
)

// localHost reports whether host points at this machine. localhost and
// loopback addresses are local. A name, for example the Docker container
// name of a sibling container on this host, is local when it resolves to
// an address of a local network. An IP address is local when it is on a
// local network. A host that cannot be resolved is treated as remote.
func localHost(host string) bool {
	if host == "" || host == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if ip != nil && (ip.IsLoopback() || ip.IsUnspecified()) {
		return true
	}
	localHostMu.Lock()
	if entry, ok := localHostCache[host]; ok && time.Now().Before(entry.expires) {
		localHostMu.Unlock()
		return entry.local
	}
	localHostMu.Unlock()
	var resolved []net.IP
	if ip != nil {
		resolved = []net.IP{ip}
	} else if ips, err := lookupHostIP(host); err == nil {
		resolved = ips
	}
	local := false
	nets := localNetworks()
	for _, addr := range resolved {
		if addr.IsLoopback() {
			local = true
			break
		}
		for _, network := range nets {
			if network.Contains(addr) {
				local = true
				break
			}
		}
		if local {
			break
		}
	}
	localHostMu.Lock()
	localHostCache[host] = localHostEntry{local: local, expires: time.Now().Add(localHostTTL)}
	localHostMu.Unlock()
	return local
}

// remoteMetrics reports whether the metrics URL of the model points at
// another host. Process data is local only, so a remote model on a
// coinciding port or name must not get the identity of a local process.
func remoteMetrics(model config.Model) bool {
	parsed, err := url.ParseRequestURI(model.MetricsURL)
	if err != nil {
		return false
	}
	return !localHost(parsed.Hostname())
}

// StartedAt returns the start time of the vLLM process of model.
func StartedAt(model config.Model) time.Time {
	if remoteMetrics(model) {
		return time.Time{}
	}
	pid, err := findVLLMPid(model)
	if err != nil {
		return time.Time{}
	}
	out, err := exec.Command("ps", "-o", "etimes=", "-p", pid).Output()
	if err != nil {
		return time.Time{}
	}
	elapsed, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Now().Add(-time.Duration(elapsed) * time.Second)
}

// readCmdlineArgs reads a process's argv from /proc/<pid>/cmdline, which is
// NUL-separated and therefore avoids shell-quoting ambiguity entirely.
func readCmdlineArgs(pid string) ([]string, error) {
	data, err := os.ReadFile(procRoot + "/" + pid + "/cmdline")
	if err != nil {
		return nil, err
	}
	return discovery.SplitCmdline(data), nil
}

var argValue = discovery.FlagValue

func speculativeConfig(args []string) string {
	if config := argValue(args, "--speculative-config"); config != "" {
		return config
	}
	model := argValue(args, "--speculative-config.model")
	tokens := argValue(args, "--speculative-config.num_speculative_tokens")
	if model == "" && tokens == "" {
		return ""
	}
	method := "speculative"
	lowerModel := strings.ToLower(model)
	for _, candidate := range []string{"dspark", "dflash", "mtp"} {
		if strings.Contains(lowerModel, candidate) {
			method = candidate
			break
		}
	}
	config := map[string]any{"method": method, "model": model}
	if parsed, err := strconv.Atoi(tokens); err == nil {
		config["num_speculative_tokens"] = parsed
	}
	encoded, _ := json.Marshal(config)
	return string(encoded)
}

// DisplayName returns the served model name, the model base name, or fallback.
func DisplayName(info sample.ServerInfo, fallback string) string {
	if info.ServedModelName != "" {
		return info.ServedModelName
	}
	if info.Model != "" {
		parts := strings.Split(info.Model, "/")
		return parts[len(parts)-1]
	}
	return fallback
}

// systemctl is a variable so that tests can replace it.
var systemctl = func(args ...string) ([]byte, error) {
	return exec.Command("systemctl", args...).Output()
}

// systemdProperty reads prop of the model unit. Discovery sets UserUnit from
// the cgroup of the process. For a configured unit, the system manager is
// asked first. If it does not know the unit, the user manager is asked.
func systemdProperty(model config.Model, prop string) string {
	if model.Unit == "" {
		return ""
	}
	scopes := [][]string{nil, {"--user"}}
	if model.UserUnit {
		scopes = scopes[1:]
	}
	for _, scope := range scopes {
		args := append(append([]string(nil), scope...), "show", model.Unit, "--property=LoadState,"+prop)
		out, err := systemctl(args...)
		if err != nil {
			continue
		}
		values := map[string]string{}
		for _, line := range strings.Split(string(out), "\n") {
			if key, value, found := strings.Cut(strings.TrimSpace(line), "="); found {
				values[key] = value
			}
		}
		if values["LoadState"] == "loaded" {
			return values[prop]
		}
	}
	return ""
}

// Identity reads the model arguments from the vLLM process and returns its PID.
func Identity(model config.Model) (sample.ServerInfo, string) {
	info := sample.ServerInfo{}
	processPID := ""

	if remoteMetrics(model) {
		// The model runs on another host; there is no local process to read.
	} else if pid, err := findVLLMPid(model); err == nil {
		processPID = pid
		if args, aerr := readCmdlineArgs(pid); aerr == nil {
			info.Model = argValue(args, "--model")
			if info.Model == "" {
				for i, a := range args {
					if a == "serve" && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
						info.Model = args[i+1]
						break
					}
				}
			}
			info.ServedModelName = argValue(args, "--served-model-name")
			info.MaxModelLen = argValue(args, "--max-model-len")
			info.GPUMemUtilization = argValue(args, "--gpu-memory-utilization")
			info.MaxNumBatchedTokens = argValue(args, "--max-num-batched-tokens")
			info.SpeculativeConfig = speculativeConfig(args)
		}
	}

	if info.ServedModelName == "" {
		info.ServedModelName = vllm.ServedModelName(model.MetricsURL)
	}
	return info, processPID
}

// ServerInfo adds service and version data to the model identity.
func ServerInfo(model config.Model, vllmVersion, kernelVersion string) sample.ServerInfo {
	info, processPID := Identity(model)
	return serverInfo(model, info, processPID, vllmVersion, kernelVersion)
}

func serverInfo(model config.Model, info sample.ServerInfo, processPID, vllmVersion, kernelVersion string) sample.ServerInfo {
	activeSince := systemdProperty(model, "ActiveEnterTimestamp")
	info.ServiceActiveSince = activeSince
	// Process age is authoritative; oneshot compose units stay active across container restarts.
	if processPID != "" {
		if out, err := exec.Command("ps", "-o", "etimes=", "-p", processPID).Output(); err == nil {
			if elapsed, parseErr := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64); parseErr == nil {
				info.ServiceUptimeSeconds = elapsed
			}
		}
	}
	if info.ServiceUptimeSeconds == 0 && activeSince != "" {
		if t, terr := time.Parse("Mon 2006-01-02 15:04:05 MST", activeSince); terr == nil {
			info.ServiceUptimeSeconds = int64(time.Since(t).Seconds())
		}
	}
	info.ServiceRestarts = systemdProperty(model, "NRestarts")
	info.VLLMVersion = vllmVersion
	info.KernelVersion = kernelVersion

	return info
}
