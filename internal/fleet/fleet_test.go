package fleet

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/awlx/vllm-dashboard/internal/collect/process"
	"github.com/awlx/vllm-dashboard/internal/config"
	"github.com/awlx/vllm-dashboard/internal/sample"
	"github.com/awlx/vllm-dashboard/internal/store"
)

func TestPeerAPIForwardsModelAndDecodesResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/metrics" || r.URL.Query().Get("model") != "model-a" {
			t.Fatalf("unexpected peer request: %s", r.URL.String())
		}
		_ = json.NewEncoder(w).Encode([]sample.Sample{{Time: 123, Running: 2}})
	}))
	defer server.Close()

	f := New(config.Config{}, store.New(config.Config{}), process.NewCache("", ""))
	var samples []sample.Sample
	if err := f.PeerAPI(t.Context(), config.Peer{Key: "node-b", URL: server.URL}, "/api/metrics", "model-a", &samples); err != nil {
		t.Fatal(err)
	}
	if len(samples) != 1 || samples[0].Running != 2 {
		t.Fatalf("unexpected samples: %+v", samples)
	}
}

// Labels keep instances of the same model name apart. Each step is used only
// when it tells every instance of the group apart: the GPUs, the node plus
// the GPUs, the node, the port, and as a last resort a running number.
func TestAssignModelLabels(t *testing.T) {
	gpus := func(key string, indexes ...int) []sample.GPUModelMem {
		var models []sample.GPUModelMem
		for _, index := range indexes {
			models = append(models, sample.GPUModelMem{GPU: index, Model: key, MB: 1000})
		}
		return models
	}
	item := func(key, name, node, port string, models []sample.GPUModelMem) sample.ModelOverview {
		return sample.ModelOverview{
			Key: key, Name: name, NodeName: node, Port: port,
			Latest: sample.Sample{GPUModels: models},
		}
	}
	tests := []struct {
		name  string
		items []sample.ModelOverview
		want  []string
	}{
		{
			name: "single instances keep their names",
			items: []sample.ModelOverview{
				item("n/qwen-main", "qwen-main", "n", "", nil),
				item("n/qwen-minor", "qwen-minor", "n", "", nil),
			},
			want: []string{"qwen-main", "qwen-minor"},
		},
		{
			name: "same node, different GPUs",
			items: []sample.ModelOverview{
				item("n/qwen3", "qwen3", "de-01", "8000", gpus("qwen3", 0)),
				item("n/vllm-8001", "qwen3", "de-01", "8001", gpus("vllm-8001", 1)),
			},
			want: []string{"qwen3 · GPU 0", "qwen3 · GPU 1"},
		},
		{
			name: "cross node, same GPU index",
			items: []sample.ModelOverview{
				item("a/qwen3", "qwen3", "node-a", "8000", gpus("qwen3", 0)),
				item("b/qwen3", "qwen3", "node-b", "8000", gpus("qwen3", 0)),
			},
			want: []string{"qwen3 · node-a GPU 0", "qwen3 · node-b GPU 0"},
		},
		{
			name: "same node, same GPU set",
			items: []sample.ModelOverview{
				item("n/qwen3", "qwen3", "de-01", "8000", gpus("qwen3", 0, 1)),
				item("n/vllm-8001", "qwen3", "de-01", "8001", gpus("vllm-8001", 0, 1)),
			},
			want: []string{"qwen3 · :8000", "qwen3 · :8001"},
		},
		{
			name: "no attribution on one node",
			items: []sample.ModelOverview{
				item("n/qwen3", "qwen3", "de-01", "8000", nil),
				item("n/vllm-8001", "qwen3", "de-01", "8001", nil),
			},
			want: []string{"qwen3 · :8000", "qwen3 · :8001"},
		},
		{
			name: "no attribution on two nodes",
			items: []sample.ModelOverview{
				item("a/qwen3", "qwen3", "node-a", "8000", nil),
				item("b/qwen3", "qwen3", "node-b", "8000", nil),
			},
			want: []string{"qwen3 · node-a", "qwen3 · node-b"},
		},
		{
			name: "peer without a port falls back to its key",
			items: []sample.ModelOverview{
				item("n/qwen3", "qwen3", "de-01", "8000", nil),
				item("n/vllm-8001", "qwen3", "de-01", "", nil),
			},
			want: []string{"qwen3 · :8000", "qwen3 · vllm-8001"},
		},
		{
			name: "duplicate node names fall back to the port",
			items: []sample.ModelOverview{
				item("a/qwen3", "qwen3", "same-name", "8000", nil),
				item("b/qwen3", "qwen3", "same-name", "8001", nil),
			},
			want: []string{"qwen3 · :8000", "qwen3 · :8001"},
		},
		{
			name: "three instances, two on the same GPU set",
			items: []sample.ModelOverview{
				item("n/qwen3", "qwen3", "de-01", "8000", gpus("qwen3", 0)),
				item("n/vllm-8001", "qwen3", "de-01", "8001", gpus("vllm-8001", 0)),
				item("n/vllm-8002", "qwen3", "de-01", "8002", gpus("vllm-8002", 1)),
			},
			want: []string{"qwen3 · :8000", "qwen3 · :8001", "qwen3 · :8002"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			items := append([]sample.ModelOverview(nil), test.items...)
			assignModelLabels(items)
			seen := map[string]bool{}
			for index, want := range test.want {
				if items[index].Label != want {
					t.Errorf("label %d = %q, want %q", index, items[index].Label, want)
				}
				if seen[items[index].Label] {
					t.Errorf("label %q is not unique", items[index].Label)
				}
				seen[items[index].Label] = true
			}
		})
	}
}

// Two local instances of the same model reach the overview with distinct
// labels, so the switcher and the chart legends stay unambiguous.
func TestCombinedOverviewLabelsDuplicateLocalModels(t *testing.T) {
	cfg := config.Config{Node: config.Node{Key: "de-01", Name: "de-01", Models: []config.Model{
		{Key: "qwen3", Name: "qwen3", Port: "8000"},
		{Key: "vllm-8001", Name: "qwen3", Port: "8001"},
	}}}
	overview := New(cfg, store.New(cfg), process.NewCache("", "")).CombinedOverview(t.Context())
	if len(overview) != 2 {
		t.Fatalf("unexpected overview: %+v", overview)
	}
	want := []string{"qwen3 · :8000", "qwen3 · :8001"}
	for index, label := range want {
		if overview[index].Label != label {
			t.Errorf("label %d = %q, want %q", index, overview[index].Label, label)
		}
	}
}

// The overview carries the port so that the UI can tell apart two instances
// of the same model on one node.
func TestLocalOverviewCarriesThePort(t *testing.T) {
	cfg := config.Config{Node: config.Node{Key: "node-a", Name: "Node A", Models: []config.Model{{Key: "m", Name: "Model A", Port: "8000"}}}}
	overview := New(cfg, store.New(cfg), process.NewCache("", "")).LocalOverview()
	if len(overview) != 1 || overview[0].Port != "8000" || overview[0].Key != "node-a/m" {
		t.Fatalf("unexpected overview: %+v", overview)
	}
}

func TestCombinedOverviewScopesPeerModels(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]sample.ModelOverview{{Key: "node-b/model-a", Name: "Model A"}})
	}))
	defer server.Close()

	cfg := config.Config{
		Node:  config.Node{Key: "node-a", Name: "Node A"},
		Peers: []config.Peer{{Key: "node-b", Name: "Node B", Hostname: "node-b.example.net", URL: server.URL}},
	}
	overview := New(cfg, store.New(cfg), process.NewCache("", "")).CombinedOverview(t.Context())
	if len(overview) != 1 || overview[0].Key != "node-b/model-a" || overview[0].NodeName != "node-b" {
		t.Fatalf("unexpected overview: %+v", overview)
	}
	if overview[0].Label != "Model A" {
		t.Fatalf("overview did not label the model: %+v", overview)
	}
}

func TestResolvePeersUsesReportedIdentity(t *testing.T) {
	reports := map[string]NodeInfo{}
	handler := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/node":
				info, ok := reports[name]
				if !ok {
					http.NotFound(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(info)
			case "/api/overview":
				_ = json.NewEncoder(w).Encode([]sample.ModelOverview{{Key: "m", Name: "M", NodeName: reports[name].Hostname}})
			}
		}
	}
	reports["b"] = NodeInfo{Key: "gpu-b", Hostname: "gpu-b.example.net"}
	reports["c"] = NodeInfo{Key: "local", Name: "Clash"}
	b, c, d := httptest.NewServer(handler("b")), httptest.NewServer(handler("c")), httptest.NewServer(handler("d"))
	defer b.Close()
	defer c.Close()
	defer d.Close()

	cfg := config.Config{
		Node:  config.Node{Key: "local", Name: "Local"},
		Peers: []config.Peer{{Key: "fallback-b", Name: "b", URL: b.URL}, {Key: "fallback-c", Name: "c", URL: c.URL}, {Key: "fallback-d", Name: "d", URL: d.URL}},
	}
	f := New(cfg, store.New(cfg), process.NewCache("", ""))
	f.ResolvePeers()
	peers := f.Peers()
	if peers[0].Key != "gpu-b" || peers[0].Hostname != "gpu-b.example.net" || peers[0].Name != "" {
		t.Errorf("resolved peer = %+v", peers[0])
	}
	if peers[1].Key != "fallback-c" {
		t.Errorf("peer with a key in use = %+v", peers[1])
	}
	if peers[2].Key != "fallback-d" || peers[2].Name != "d" {
		t.Errorf("peer without /api/node = %+v", peers[2])
	}
	if _, model, ok := f.PeerForModel("gpu-b/m"); !ok || model != "m" {
		t.Errorf("PeerForModel(gpu-b/m) = %q, %v", model, ok)
	}
	overview := f.CombinedOverview(t.Context())
	if len(overview) != 3 || overview[0].Key != "gpu-b/m" || overview[0].NodeName != "gpu-b.example.net" || overview[2].NodeName != "d" {
		t.Errorf("overview = %+v", overview)
	}
}
