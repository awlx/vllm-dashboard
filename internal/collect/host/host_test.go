package host

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCPUTemperature(t *testing.T) {
	root := t.TempDir()
	add := func(zone, kind, temp string) {
		dir := filepath.Join(root, "thermal_zone"+zone)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		for name, value := range map[string]string{"type": kind, "temp": temp} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(value+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	add("0", "acpitz", "90000")
	add("1", "x86_pkg_temp", "N/A")
	if cpuTemperature(root) != nil {
		t.Fatal("reported a missing CPU sensor")
	}
	add("2", "x86_pkg_temp", "49250")
	add("3", "x86_pkg_temp", "43000")
	if got := cpuTemperature(root); got == nil || *got != 49.25 {
		t.Fatalf("expected hottest package at 49.25 C, got %v", got)
	}
}

func TestAverageClockKHz(t *testing.T) {
	got := averageClockKHz([]string{"2808000\n", "3900000", "offline", "0"})
	if got != 3354 {
		t.Fatalf("average clock = %.0f MHz, want 3354", got)
	}
}

func TestParseKernelVersion(t *testing.T) {
	for input, want := range map[string]string{
		"6.11.0-1016-nvidia\n": "6.11.0-1016-nvidia",
		"6.8.0-85-generic":     "6.8.0-85-generic",
		"":                     "",
		"6.8 bad\"label":       "",
		"-leading-dash":        "",
	} {
		if got := parseKernelVersion(input); got != want {
			t.Errorf("parseKernelVersion(%q) = %q, want %q", input, got, want)
		}
	}
}
