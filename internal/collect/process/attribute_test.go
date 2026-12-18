package process

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/awlx/vllm-dashboard/internal/config"
)

// writeProc writes the cmdline and status of one process to the fake /proc
// root. cmdline is NUL-separated, like the real /proc.
func writeProc(t *testing.T, root string, pid int, cmdline []string, ppid int) {
	t.Helper()
	dir := filepath.Join(root, strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte(strings.Join(cmdline, "\x00")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "status"), []byte(fmt.Sprintf("Name:\ttest\nPPid:\t%d\n", ppid)), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAnonymousMB(t *testing.T) {
	old := procRoot
	procRoot = t.TempDir()
	t.Cleanup(func() { procRoot = old })
	writeProc(t, procRoot, 7, []string{"server"}, 1)
	data := []byte("VmRSS:\t10240 kB\nRssAnon:\t3072 kB\nRssFile:\t7168 kB\n")
	if err := os.WriteFile(filepath.Join(procRoot, "7", "status"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if mb, err := AnonymousMB(7); err != nil || mb != 3 {
		t.Fatalf("anonymous memory = %v MiB, error %v", mb, err)
	}
}

func TestAttribute(t *testing.T) {
	root := t.TempDir()
	writeProc(t, root, 1, []string{"/sbin/init"}, 0)
	server := []string{"vllm", "serve", "Qwen/Qwen3-4B-Instruct", "--port", "8000"}
	writeProc(t, root, 100, server, 1)
	// A direct engine worker of the server.
	writeProc(t, root, 200, []string{"python3", "-c", "spawn_main"}, 100)
	// A worker of a worker.
	writeProc(t, root, 600, []string{"python3", "-c", "spawn_main"}, 100)
	writeProc(t, root, 500, []string{"python3", "-c", "spawn_main"}, 600)
	// An unrelated process.
	writeProc(t, root, 300, []string{"firefox"}, 1)
	// A server with a custom served name.
	writeProc(t, root, 700, []string{"vllm", "serve", "--model", "org/big-model", "--served-model-name", "big"}, 1)

	models := []config.Model{
		{Key: "qwen3-4b-instruct", Name: "Qwen/Qwen3-4B-Instruct"},
		{Key: "big", Name: "big"},
	}
	got := AttributeAt(root, models, []int{100, 200, 300, 400, 500, 700})
	want := map[int]string{
		100: "qwen3-4b-instruct",
		200: "qwen3-4b-instruct",
		300: OtherModel,
		400: OtherModel,
		500: "qwen3-4b-instruct",
		700: "big",
	}
	for pid, key := range want {
		if got[pid] != key {
			t.Errorf("pid %d = %q, want %q", pid, got[pid], key)
		}
	}
}

func TestAttributeRenamedServer(t *testing.T) {
	root := t.TempDir()
	writeProc(t, root, 100, []string{"tensorfold-native", "serve", "/model", "--name", "new", "--port", "8890"}, 1)
	writeProc(t, root, 101, []string{"worker"}, 100)
	models := []config.Model{{Key: "primary", Name: "old", Port: "8890", MetricsURL: "http://127.0.0.1:8890/metrics"}}
	if got := AttributeAt(root, models, []int{101})[101]; got != "primary" {
		t.Fatalf("renamed server worker: %q", got)
	}
	models = append(models, config.Model{Key: "second", Port: "8890"})
	if got := AttributeAt(root, models, []int{100})[100]; got != OtherModel {
		t.Fatalf("ambiguous port: %q", got)
	}
}

func TestAttributeUnknownServer(t *testing.T) {
	root := t.TempDir()
	writeProc(t, root, 1, []string{"/sbin/init"}, 0)
	writeProc(t, root, 100, []string{"vllm", "serve", "org/unknown-model", "--port", "8000"}, 1)
	got := AttributeAt(root, nil, []int{100})
	if got[100] != OtherModel {
		t.Fatalf("server of an unknown model = %q, want %q", got[100], OtherModel)
	}
}

// A model that is configured by the container name of a sibling container
// on this host is local: the name resolves to an address of a local
// network, and the container's server may claim its processes.
func TestAttributeResolvesContainerName(t *testing.T) {
	_, bridge, _ := net.ParseCIDR("172.18.0.0/16")
	originalLookup, originalNets := lookupHostIP, localNetworks
	defer func() { lookupHostIP, localNetworks = originalLookup, originalNets }()
	localHostMu.Lock()
	localHostCache = map[string]localHostEntry{}
	localHostMu.Unlock()
	localNetworks = func() []*net.IPNet { return []*net.IPNet{bridge} }
	lookupHostIP = func(host string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("172.18.0.5")}, nil
	}

	root := t.TempDir()
	writeProc(t, root, 1, []string{"/sbin/init"}, 0)
	writeProc(t, root, 100, []string{"python3", "/usr/local/bin/vllm", "serve", "Qwen/Qwen3-4B-Instruct", "--max-model-len", "131072"}, 1)
	// The engine worker holds the GPU memory; its parent is the server.
	writeProc(t, root, 200, []string{"VLLM::EngineCore"}, 100)

	models := []config.Model{
		{Key: "qwen-main", Name: "Qwen/Qwen3-4B-Instruct", MetricsURL: "http://qwen-main:8000/metrics"},
	}
	got := AttributeAt(root, models, []int{100, 200})
	for pid, want := range map[int]string{100: "qwen-main", 200: "qwen-main"} {
		if got[pid] != want {
			t.Errorf("pid %d = %q, want %q", pid, got[pid], want)
		}
	}
}

// A remote node model whose served name matches a local server must not
// claim the local process; the local model with the same name wins.
func TestAttributeSkipsRemoteModels(t *testing.T) {
	root := t.TempDir()
	writeProc(t, root, 1, []string{"/sbin/init"}, 0)
	server := []string{"vllm", "serve", "Qwen/Qwen3-4B-Instruct", "--port", "8000"}
	writeProc(t, root, 100, server, 1)

	models := []config.Model{
		{Key: "qwen3-4b-instruct", Name: "Qwen/Qwen3-4B-Instruct", MetricsURL: "http://127.0.0.1:8000/metrics"},
		{Key: "gpu1", Name: "Qwen/Qwen3-4B-Instruct", MetricsURL: "http://gpu1.example.com:8003/metrics"},
	}
	got := AttributeAt(root, models, []int{100})
	if got[100] != "qwen3-4b-instruct" {
		t.Fatalf("local server = %q, want local model key, got remote claim", got[100])
	}
}
