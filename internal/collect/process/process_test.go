package process

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/awlx/vllm-dashboard/internal/config"
	"github.com/awlx/vllm-dashboard/internal/sample"
)

func TestSpeculativeConfigFromDottedArgs(t *testing.T) {
	args := []string{
		"--speculative-config.model", "example/Model-DFlash",
		"--speculative-config.num_speculative_tokens", "3",
	}
	got := speculativeConfig(args)
	want := `{"method":"dflash","model":"example/Model-DFlash","num_speculative_tokens":3}`
	if got != want {
		t.Fatalf("speculative config = %s, want %s", got, want)
	}
}

func TestTensorFoldRuntimeIdentity(t *testing.T) {
	old := procRoot
	procRoot = t.TempDir()
	t.Cleanup(func() { procRoot = old })
	dir := filepath.Join(procRoot, "42")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	args := "tensorfold-native\x00serve\x00/models/packed\x00--name\x00chat.v2\x00"
	if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte(args), 0600); err != nil {
		t.Fatal(err)
	}
	info, pid := Identity(config.Model{Port: "8000"})
	if pid != "42" || info.Model != "/models/packed" || DisplayName(info, "fallback") != "chat.v2" {
		t.Fatalf("pid %q, identity %+v", pid, info)
	}
}

func TestModelDisplayNameUsesRuntimeIdentity(t *testing.T) {
	info := sample.ServerInfo{ServedModelName: "nemotron-3.5-lightning-30b-a3b"}
	if got := DisplayName(info, "Secondary model"); got != info.ServedModelName {
		t.Fatalf("display name = %q, want %q", got, info.ServedModelName)
	}
}

func TestServesVLLMOnPort(t *testing.T) {
	for _, testcase := range []struct {
		args []string
		want bool
	}{
		{[]string{"/usr/bin/vllm", "serve", "org/model", "--port", "8888"}, true},
		{[]string{"/opt/venv/bin/python", "-m", "vllm.entrypoints.cli.main", "serve", "/models/tp1", "--port=8888"}, true},
		{[]string{"/usr/bin/vllm", "serve", "org/model", "--port", "88880"}, false},
		{[]string{"bash", "-lc", "vllm serve org/model --port 8888"}, false},
		{[]string{"/home/user/.local/bin/vllm-dashboard"}, false},
	} {
		if got := servesVLLMOnPort(testcase.args, "8888"); got != testcase.want {
			t.Errorf("servesVLLMOnPort(%q) = %v, want %v", testcase.args, got, testcase.want)
		}
	}
}

func TestFindVLLMPidUsesProcRoot(t *testing.T) {
	root := t.TempDir()
	for pid, args := range map[string]string{
		"40": "python\x00-m\x00vllm.entrypoints.openai.api_server\x00--model\x00org/m\x00--port\x008001\x00",
		"30": "vllm\x00serve\x00org/m\x00",
		"20": "bash\x00-lc\x00vllm serve org/m --port 8001\x00",
	} {
		if err := os.MkdirAll(filepath.Join(root, pid), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, pid, "cmdline"), []byte(args), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	original := procRoot
	procRoot = root
	defer func() { procRoot = original }()
	for port, want := range map[string]string{"8001": "40", "8000": "30", "8002": ""} {
		if got, _ := findVLLMPid(config.Model{Port: port}); got != want {
			t.Errorf("findVLLMPid(port %s) = %q, want %q", port, got, want)
		}
	}
}

// Two containers that run the default port on this host must not exchange
// their identity: the server that serves the model wins, and a model that
// matches no server keeps the deterministic lowest-PID fallback.
func TestFindVLLMPidDistinguishesServersOnOnePort(t *testing.T) {
	root := t.TempDir()
	writeProc(t, root, 1, []string{"/sbin/init"}, 0)
	writeProc(t, root, 100, []string{"python3", "/usr/local/bin/vllm", "serve", "org/a", "--max-model-len", "8192"}, 1)
	writeProc(t, root, 200, []string{"python3", "/usr/local/bin/vllm", "serve", "--model", "org/b", "--max-model-len", "131072"}, 1)
	original := procRoot
	procRoot = root
	defer func() { procRoot = original }()
	for model, want := range map[config.Model]string{
		{Key: "a", Name: "org/a", Port: "8000"}: "100",
		{Key: "b", Name: "org/b", Port: "8000"}: "200",
		{Key: "c", Name: "org/c", Port: "8000"}: "100",
		{Key: "b", Name: "org/b", Port: "8001"}: "",
	} {
		if got, _ := findVLLMPid(model); got != want {
			t.Errorf("findVLLMPid(%s, port %s) = %q, want %q", model.Name, model.Port, got, want)
		}
	}
}

// The name of a sibling container on this host resolves to an address of a
// local network and is local. A name or IP on another network, and a name
// that does not resolve, are remote.
func TestRemoteMetricsLocalHost(t *testing.T) {
	_, bridge, _ := net.ParseCIDR("172.18.0.0/16")
	_, lan, _ := net.ParseCIDR("192.168.1.0/24")
	originalLookup, originalNets := lookupHostIP, localNetworks
	defer func() { lookupHostIP, localNetworks = originalLookup, originalNets }()
	localHostMu.Lock()
	localHostCache = map[string]localHostEntry{}
	localHostMu.Unlock()
	localNetworks = func() []*net.IPNet { return []*net.IPNet{bridge, lan} }
	lookups := map[string]int{}
	lookupHostIP = func(host string) ([]net.IP, error) {
		lookups[host]++
		switch host {
		case "qwen-main":
			return []net.IP{net.ParseIP("172.18.0.5")}, nil
		case "other-node":
			return []net.IP{net.ParseIP("192.168.2.10")}, nil
		case "gone":
			return nil, errors.New("no such host")
		}
		return nil, errors.New("unexpected host " + host)
	}
	for _, testcase := range []struct {
		url  string
		want bool
	}{
		{"http://localhost:8000/metrics", false},
		{"http://127.0.0.1:8000/metrics", false},
		{"http://172.18.0.5:8000/metrics", false},
		{"http://qwen-main:8000/metrics", false},
		{"http://192.168.2.10:8000/metrics", true},
		{"http://other-node:8000/metrics", true},
		{"http://gone:8000/metrics", true},
	} {
		if got := remoteMetrics(config.Model{MetricsURL: testcase.url}); got != testcase.want {
			t.Errorf("remoteMetrics(%q) = %v, want %v", testcase.url, got, testcase.want)
		}
	}
	// The second call of the same host comes from the cache.
	if got := remoteMetrics(config.Model{MetricsURL: "http://qwen-main:8000/metrics"}); got {
		t.Errorf("remoteMetrics(cached qwen-main) = %v, want false", got)
	}
	if lookups["qwen-main"] != 1 {
		t.Errorf("qwen-main resolved %d times, want 1 (cached)", lookups["qwen-main"])
	}
}

func TestSystemdPropertyDetectsUnitScope(t *testing.T) {
	units := map[string]string{"system": "vllm-a.service", "user": "vllm-b.service"}
	var calls []string
	original := systemctl
	systemctl = func(args ...string) ([]byte, error) {
		scope, unit := "system", args[1]
		if args[0] == "--user" {
			scope, unit = "user", args[2]
		}
		calls = append(calls, scope+":"+unit)
		if units[scope] == unit {
			return []byte("LoadState=loaded\nNRestarts=" + scope + "\n"), nil
		}
		return []byte("LoadState=not-found\nNRestarts=0\n"), nil
	}
	defer func() { systemctl = original }()

	for _, testcase := range []struct {
		model config.Model
		want  string
		calls int
	}{
		{config.Model{Unit: "vllm-a.service"}, "system", 1},
		{config.Model{Unit: "vllm-b.service"}, "user", 2},
		{config.Model{Unit: "vllm-b.service", UserUnit: true}, "user", 1},
		{config.Model{Unit: "missing.service"}, "", 2},
		{config.Model{}, "", 0},
	} {
		calls = nil
		if got := systemdProperty(testcase.model, "NRestarts"); got != testcase.want || len(calls) != testcase.calls {
			t.Errorf("systemdProperty(%+v) = %q after %v, want %q after %d calls", testcase.model, got, calls, testcase.want, testcase.calls)
		}
	}
}

func TestIdentitySkipsRemoteModels(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "40"), 0o755); err != nil {
		t.Fatal(err)
	}
	args := "vllm\x00serve\x00org/m\x00--port\x008000\x00"
	if err := os.WriteFile(filepath.Join(root, "40", "cmdline"), []byte(args), 0o644); err != nil {
		t.Fatal(err)
	}
	original := procRoot
	procRoot = root
	defer func() { procRoot = original }()

	remote := config.Model{Port: "8000", MetricsURL: "http://192.0.2.5:8000/metrics"}
	info, pid := Identity(remote)
	if pid != "" || info.Model != "" || info.ServedModelName != "" {
		t.Errorf("remote identity = %+v, pid %q, want empty", info, pid)
	}

	local := config.Model{Port: "8000", MetricsURL: "http://127.0.0.1:8000/metrics"}
	info, pid = Identity(local)
	if pid != "40" || info.Model != "org/m" {
		t.Errorf("local identity = %+v, pid %q, want org/m and 40", info, pid)
	}
}
