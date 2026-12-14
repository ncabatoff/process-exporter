package proc

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type procList []Proc

func (ps procList) get(i int) Proc { return ps[i] }
func (ps procList) length() int    { return len(ps) }

type countingProc struct {
	Proc
	metrics, threads int
}

func (p *countingProc) GetMetrics() (Metrics, int, error) {
	p.metrics++
	return p.Proc.GetMetrics()
}

func (p *countingProc) GetThreads() ([]Thread, error) {
	p.threads++
	return p.Proc.GetThreads()
}

func TestTrackerSamplesOnlySelectedProcesses(t *testing.T) {
	for _, children := range []bool{false, true} {
		tr := NewTracker(newNamer("parent", "own"), children, true, 0, false)
		// List descendants before their parents. An explicit match wins
		// over inheritance, and the other family never needs a sample.
		for scan := 0; scan < 2; scan++ {
			ignored := &countingProc{Proc: newProcParent(5, "worker", 4)}
			child := &countingProc{Proc: newProcParent(3, "worker", 2)}
			ps := procList{ignored, child, newProcParent(2, "own", 1),
				newProcParent(1, "parent", 0), newProcParent(4, "other", 0)}
			errs, updates, err := tr.Update(&procIterator{procs: ps, idx: -1})
			noerr(t, err)
			if errs != (CollectErrors{}) || ignored.metrics != 0 || ignored.threads != 0 {
				t.Fatalf("scan %d: unexpected reads for ignored child: %+v, errors %+v", scan, ignored, errs)
			}
			want := 0
			if children {
				want = 1
			}
			groups := map[string]int{}
			for _, u := range updates {
				groups[u.GroupName]++
			}
			if child.metrics != want || child.threads != want || len(updates) != 2+want ||
				groups["parent"] != 1 || groups["own"] != 1+want {
				t.Fatalf("children=%t, scan %d: child %+v, groups %v", children, scan, child, groups)
			}
		}
	}
}

func TestTrackerCursorOnlyIterator(t *testing.T) {
	type cursor struct{ Iter }
	tr := NewTracker(newNamer("parent"), true, false, 0, false)
	child := newProcParent(2, "worker", 1)
	child.ResidentBytes = 42
	_, updates, err := tr.Update(cursor{procInfoIter(child, newProcParent(1, "parent", 0))})
	noerr(t, err)
	if len(updates) != 2 || updates[0].ResidentBytes+updates[1].ResidentBytes != 42 {
		t.Fatalf("expected the child's sample to survive Next and Close, got %+v", updates)
	}
}

func TestTrackerRecheckUnmatched(t *testing.T) {
	fs, err := NewFS("../fixtures", false)
	noerr(t, err)
	// The fixture lacks smaps and task. Only a selected process should
	// report a partial read, including when a later recheck selects it.
	fs.GatherSMaps = true
	names := newNamer()
	tr := NewTracker(names, true, true, 0, false)
	errs, updates, err := tr.Update(fs.AllProcs())
	noerr(t, err)
	if errs != (CollectErrors{}) || len(updates) != 0 {
		t.Fatalf("unmatched: errors %+v, updates %+v", errs, updates)
	}
	names["process-exporte"] = struct{}{}
	errs, updates, err = tr.Update(fs.AllProcs())
	noerr(t, err)
	if errs != (CollectErrors{Partial: 1}) || len(updates) != 1 {
		t.Fatalf("matched: errors %+v, updates %+v", errs, updates)
	}
}

func TestTrackerFailedScanPreservesFirstDelta(t *testing.T) {
	tr := NewTracker(newNamer("worker"), false, false, 0, false)
	tr.firstUpdateAt = time.Unix(0, 0)
	p := newProcStart(1, "worker", 1)
	p.ReadBytes = 100
	it := procInfoIter(p)
	it.err = errors.New("incomplete scan")
	if _, _, err := tr.Update(it); err == nil {
		t.Fatal("expected scan error")
	}
	p.ReadBytes = 130
	_, updates, err := tr.Update(procInfoIter(p))
	noerr(t, err)
	if len(updates) != 1 || updates[0].Latest.ReadBytes != 130 {
		t.Fatalf("expected all 130 bytes on the first successful scan, got %+v", updates)
	}
}

type beforeCloseIter struct {
	*procIterator
	beforeClose func()
}

func (it beforeCloseIter) Close() error {
	it.beforeClose()
	return it.procIterator.Close()
}

func selectionFixture(t *testing.T) (*FS, string) {
	t.Helper()
	dir := t.TempDir()
	noerr(t, os.Mkdir(filepath.Join(dir, "14804"), 0755))
	for _, name := range []string{"stat", "14804/stat", "14804/status", "14804/cmdline"} {
		data, err := os.ReadFile(filepath.Join("../fixtures", name))
		noerr(t, err)
		noerr(t, os.WriteFile(filepath.Join(dir, name), data, 0644))
	}
	fs, err := NewFS(dir, false)
	noerr(t, err)
	return fs, filepath.Join(dir, "14804")
}

func TestTrackerMatchingReadErrors(t *testing.T) {
	fs, dir := selectionFixture(t)
	tr := NewTracker(newNamer("process-exporte"), true, false, 0, false)
	check := func(want CollectErrors) {
		t.Helper()
		got, updates, err := tr.Update(fs.AllProcs())
		noerr(t, err)
		if got != want || len(updates) != 0 {
			t.Fatalf("got errors %+v and %d updates, want %+v and no updates", got, len(updates), want)
		}
	}
	status := filepath.Join(dir, "status")
	noerr(t, os.Rename(status, status+".saved"))
	check(CollectErrors{}) // process disappeared
	// A directory fails to read as a file even when running as root.
	noerr(t, os.Mkdir(status, 0755))
	check(CollectErrors{Read: 1})
	noerr(t, os.Remove(status))
	noerr(t, os.Rename(status+".saved", status))
	cmdline := filepath.Join(dir, "cmdline")
	noerr(t, os.Remove(cmdline))
	noerr(t, os.Mkdir(cmdline, 0755))
	check(CollectErrors{}) // cmdline is only used for matching
}

func TestTrackerDeferredChildIdentity(t *testing.T) {
	for _, change := range []string{"exit", "reuse"} {
		t.Run(change, func(t *testing.T) {
			fs, dir := selectionFixture(t)
			child, err := fs.Proc(14804)
			noerr(t, err)
			// The fixture process is a child of PID 10884.
			ps := procList{&proc{proccache{Proc: child, fs: fs}}, newProcParent(10884, "parent", 1)}
			iter := beforeCloseIter{&procIterator{procs: ps, idx: -1}, func() {
				path := filepath.Join(dir, "stat")
				if change == "exit" {
					noerr(t, os.Remove(path))
					return
				}
				data, err := os.ReadFile(path)
				noerr(t, err)
				fields := strings.Fields(string(data))
				fields[21] = "987654" // same PID, new start time
				noerr(t, os.WriteFile(path, []byte(strings.Join(fields, " ")), 0644))
			}}
			tr := NewTracker(newNamer("parent"), true, false, 0, false)
			errs, updates, err := tr.Update(iter)
			noerr(t, err)
			if errs != (CollectErrors{}) || len(updates) != 1 || updates[0].GroupName != "parent" {
				t.Fatalf("expected only the parent, got %+v, errors %+v", updates, errs)
			}
		})
	}
}

func BenchmarkTrackerRecheckUnmatched(b *testing.B) {
	fs, err := NewFS("../fixtures", false)
	if err != nil {
		b.Fatal(err)
	}
	fs.GatherSMaps = true
	fixture, err := fs.Proc(14804)
	if err != nil {
		b.Fatal(err)
	}
	p := &countingProc{}
	ps := procList{p}
	tr := NewTracker(newNamer("other"), true, true, 0, false)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p.Proc = &proc{proccache{Proc: fixture, fs: fs}}
		if _, _, err := tr.Update(&procIterator{procs: ps, idx: -1}); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(p.metrics)/float64(b.N), "metrics/op")
	b.ReportMetric(float64(p.threads)/float64(b.N), "threads/op")
}
