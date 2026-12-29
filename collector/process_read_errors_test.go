package collector

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ncabatoff/process-exporter/config"
	"github.com/prometheus/client_golang/prometheus"
)

func TestProcessReadErrorsAcrossScrapes(t *testing.T) {
	dir := t.TempDir()
	pid := filepath.Join(dir, "14804")
	// A directory in place of status makes the read fail even as root.
	if err := os.MkdirAll(filepath.Join(pid, "status"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"stat", "14804/stat", "14804/cmdline"} {
		data, err := os.ReadFile(filepath.Join("../fixtures", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	c, err := NewProcessCollector(ProcessCollectorOption{ProcFSPath: dir, Namer: config.FirstMatcher{}})
	if err != nil {
		t.Fatal(err)
	}
	defer close(c.scrapeChan)
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	check := func(want float64) {
		t.Helper()
		families, err := reg.Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range families {
			if f.GetName() == "namedprocess_scrape_procread_errors" {
				if got := f.Metric[0].GetCounter().GetValue(); got != want {
					t.Fatalf("process read errors = %v, want %v", got, want)
				}
				return
			}
		}
		t.Fatal("missing process read error counter")
	}

	check(2) // One error at startup and one on the first scrape.
	check(3)
	if err := os.RemoveAll(pid); err != nil {
		t.Fatal(err)
	}
	check(3) // No new errors after the process exits.
}
