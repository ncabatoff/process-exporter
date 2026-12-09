package collector

import (
	"strings"
	"testing"

	common "github.com/ncabatoff/process-exporter"
	"github.com/prometheus/client_golang/prometheus"
)

type matchAll struct{}

func (matchAll) MatchAndName(attr common.ProcAttributes) (bool, string) {
	return true, attr.Name
}

func (matchAll) String() string { return "matchAll" }

// countSeries runs one scrape and counts the series per metric name.
func countSeries(c prometheus.Collector) map[string]int {
	ch := make(chan prometheus.Metric)
	go func() {
		c.Collect(ch)
		close(ch)
	}()
	counts := map[string]int{}
	for m := range ch {
		desc := m.Desc().String()
		const prefix = `fqName: "`
		i := strings.Index(desc, prefix)
		if i < 0 {
			continue
		}
		name := desc[i+len(prefix):]
		name = name[:strings.Index(name, `"`)]
		counts[name]++
	}
	return counts
}

// TestDisableIOOmitsMetrics checks that the read/write byte metrics are
// reported by default and left out when DisableIO is set.
func TestDisableIOOmitsMetrics(t *testing.T) {
	for _, tc := range []struct {
		disableIO bool
		want      int
	}{
		{false, 1},
		{true, 0},
	} {
		c, err := NewProcessCollector(ProcessCollectorOption{
			ProcFSPath: "../fixtures",
			Namer:      matchAll{},
			DisableIO:  tc.disableIO,
		})
		if err != nil {
			t.Fatal(err)
		}
		counts := countSeries(c)
		for _, name := range []string{
			"namedprocess_namegroup_read_bytes_total",
			"namedprocess_namegroup_write_bytes_total",
		} {
			if got := counts[name]; got != tc.want {
				t.Errorf("DisableIO=%v: %s: got %d series, want %d",
					tc.disableIO, name, got, tc.want)
			}
		}
		if counts["namedprocess_namegroup_cpu_seconds_total"] == 0 {
			t.Errorf("DisableIO=%v: cpu_seconds_total missing", tc.disableIO)
		}
	}
}
