package proc

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeProcFixture builds a /proc tree in dir with one process, copied from
// ../fixtures/14804, whose stat flags field is replaced by flags. It has no
// smaps_rollup file, so reading one fails as it does for a kernel thread.
func writeProcFixture(t *testing.T, dir string, flags string) {
	t.Helper()
	copyFile := func(src, dst string) []byte {
		b, err := os.ReadFile(src)
		noerr(t, err)
		noerr(t, os.WriteFile(dst, b, 0o644))
		return b
	}
	copyFile("../fixtures/stat", filepath.Join(dir, "stat"))
	pdir := filepath.Join(dir, "14804")
	noerr(t, os.MkdirAll(filepath.Join(pdir, "fd"), 0o755))
	for _, f := range []string{"status", "io", "limits", "cmdline", "cgroup"} {
		copyFile(filepath.Join("../fixtures/14804", f), filepath.Join(pdir, f))
	}
	noerr(t, os.WriteFile(filepath.Join(pdir, "wchan"), []byte("0"), 0o644))

	b, err := os.ReadFile("../fixtures/14804/stat")
	noerr(t, err)
	// The flags field is the 9th; the comm field (2nd) holds no spaces here.
	fields := strings.Fields(string(b))
	fields[8] = flags
	noerr(t, os.WriteFile(filepath.Join(pdir, "stat"), []byte(strings.Join(fields, " ")+"\n"), 0o644))
}

func smapsSoftErrors(t *testing.T, flags string) int {
	t.Helper()
	dir := t.TempDir()
	writeProcFixture(t, dir, flags)
	fs, err := NewFS(dir, false)
	noerr(t, err)
	fs.GatherSMaps = true
	procs := fs.AllProcs()
	if !procs.Next() {
		t.Fatalf("no procs in fixture")
	}
	_, softerrors, err := procs.GetMetrics()
	noerr(t, err)
	noerr(t, procs.Close())
	return softerrors
}

// A user process whose smaps_rollup can't be read still counts a partial error.
func TestSMapsUnreadableUserProcess(t *testing.T) {
	if got := smapsSoftErrors(t, "1077936128"); got == 0 {
		t.Errorf("softerrors = 0, want a partial error for an unreadable smaps_rollup")
	}
}

// A kernel thread (PF_KTHREAD set) skips smaps_rollup and counts no error.
func TestSMapsSkippedForKernelThread(t *testing.T) {
	// 0x00208040: PF_KTHREAD | PF_NOFREEZE | PF_FORKNOEXEC, as kthreadd reports.
	if got := smapsSoftErrors(t, "2129984"); got != 0 {
		t.Errorf("softerrors = %d, want 0 for a kernel thread", got)
	}
}
