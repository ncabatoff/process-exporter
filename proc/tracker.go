package proc

import (
	"errors"
	"fmt"
	"log"
	"os/user"
	"strconv"
	"time"

	seq "github.com/ncabatoff/go-seq/seq"
	common "github.com/ncabatoff/process-exporter"
)

type (
	// Tracker tracks processes and records metrics.
	Tracker struct {
		// namer determines what processes to track and names them
		namer common.MatchNamer
		// tracked holds the processes are being monitored.  Processes
		// may be blacklisted such that they no longer get tracked by
		// setting their value in the tracked map to nil.
		tracked map[ID]*trackedProc
		// procIds is a map from pid to ProcId.  This is a convenience
		// to allow finding the Tracked entry of a parent process.
		procIds map[int]ID
		// firstUpdateAt is the time the first update was run. It allows to
		// count first usage of a process started between two Update() calls
		firstUpdateAt time.Time
		// trackChildren makes Tracker track descendants of procs the
		// namer wanted tracked.
		trackChildren bool
		// never ignore processes, i.e. always re-check untracked processes in case comm has changed
		recheck bool
		// limit rechecks to this much time
		recheckTimeLimit time.Duration
		username         map[int]string
		debug            bool
	}

	// Only unmatched children need to wait for a parent's group before sampling.
	candidate struct {
		IDInfo
		matched bool
		group   string
		source  Proc // non-nil if metrics have not been read yet
	}

	// Delta is an alias of Counts used to signal that its contents are not
	// totals, but rather the result of subtracting two totals.
	Delta Counts

	trackedThread struct {
		name       string
		accum      Counts
		latest     Delta
		lastUpdate time.Time
		wchan      string
	}

	// trackedProc accumulates metrics for a process, as well as
	// remembering an optional GroupName tag associated with it.
	trackedProc struct {
		// lastUpdate is used internally during the update cycle to find which procs have exited
		lastUpdate time.Time
		// static
		static  Static
		metrics Metrics
		// lastaccum is the increment to the counters seen in the last update.
		lastaccum Delta
		// groupName is the tag for this proc given by the namer.
		groupName string
		threads   map[ThreadID]trackedThread
	}

	// ThreadUpdate describes what's changed for a thread since the last cycle.
	ThreadUpdate struct {
		// ThreadName is the name of the thread based on field of stat.
		ThreadName string
		// Latest is how much the counts increased since last cycle.
		Latest Delta
	}

	// Update reports on the latest stats for a process.
	Update struct {
		// GroupName is the name given by the namer to the process.
		GroupName string
		// Latest is how much the counts increased since last cycle.
		Latest Delta
		// Memory is the current memory usage.
		Memory
		// Filedesc is the current fd usage/limit.
		Filedesc
		// Start is the time the process started.
		Start time.Time
		// NumThreads is the number of threads.
		NumThreads uint64
		// States is how many processes are in which run state.
		States
		// Wchans is how many threads are in each non-zero wchan.
		Wchans map[string]int
		// Threads are the thread updates for this process, if the Tracker
		// has trackThreads==true.
		Threads []ThreadUpdate
	}

	// CollectErrors describes non-fatal errors found while collecting proc
	// metrics.
	CollectErrors struct {
		// Read counts failures to read required process metrics, including
		// status during matching, unless the process disappeared.
		Read int
		// Partial is incremented every time we're unable to collect
		// some metrics (e.g. I/O) for a tracked proc, but we're still able
		// to get the basic stuff like cmdline and core stats.
		Partial int
	}
)

func lessUpdateGroupName(x, y Update) bool { return x.GroupName < y.GroupName }

func lessThreadUpdate(x, y ThreadUpdate) bool { return seq.Compare(x, y) < 0 }

func lessCounts(x, y Counts) bool { return seq.Compare(x, y) < 0 }

func (tp *trackedProc) getUpdate() Update {
	u := Update{
		GroupName:  tp.groupName,
		Latest:     tp.lastaccum,
		Memory:     tp.metrics.Memory,
		Filedesc:   tp.metrics.Filedesc,
		Start:      tp.static.StartTime,
		NumThreads: tp.metrics.NumThreads,
		States:     tp.metrics.States,
		Wchans:     make(map[string]int),
	}
	if tp.metrics.Wchan != "" {
		u.Wchans[tp.metrics.Wchan] = 1
	}
	if len(tp.threads) > 1 {
		for _, tt := range tp.threads {
			u.Threads = append(u.Threads, ThreadUpdate{tt.name, tt.latest})
			if tt.wchan != "" {
				u.Wchans[tt.wchan]++
			}
		}
	}
	return u
}

// NewTracker creates a Tracker.
func NewTracker(namer common.MatchNamer, trackChildren bool, recheck bool, recheckTimeLimit time.Duration, debug bool) *Tracker {
	return &Tracker{
		namer:            namer,
		tracked:          make(map[ID]*trackedProc),
		procIds:          make(map[int]ID),
		trackChildren:    trackChildren,
		recheck:          recheck,
		recheckTimeLimit: recheckTimeLimit,
		username:         make(map[int]string),
		debug:            debug,
	}
}

func (t *Tracker) track(groupName string, c *candidate, errs *CollectErrors) {
	idinfo := &c.IDInfo
	if c.source != nil {
		// The process may have exited or its PID may have been reused during
		// the scan. Verify the start time before reading the rest of /proc.
		id, err := c.source.GetProcID()
		if err != nil || id != c.ID || !t.readMetrics(c.source, idinfo, errs) {
			delete(t.procIds, c.Pid)
			return
		}
	}
	tproc := trackedProc{
		groupName: groupName,
		static:    idinfo.Static,
		metrics:   idinfo.Metrics,
	}
	if len(idinfo.Threads) > 0 {
		tproc.threads = make(map[ThreadID]trackedThread)
		for _, thr := range idinfo.Threads {
			tproc.threads[thr.ThreadID] = trackedThread{
				thr.ThreadName, thr.Counts, Delta{}, time.Time{}, thr.Wchan}
		}
	}

	// If the process started while Tracker was running, all current counter happened
	// between the last Update() and the current Update() and should be counted.
	if idinfo.StartTime.After(t.firstUpdateAt) {
		tproc.lastaccum = Delta(tproc.metrics.Counts)
	}

	t.tracked[idinfo.ID] = &tproc
}

func (t *Tracker) ignore(id ID, startTime time.Time) {
	// only ignore ID if we didn't set recheck to true
	if t.recheck {
		if t.recheckTimeLimit == 0 {
			// plain -recheck with no time limit:
			return
		}
		if startTime.Add(t.recheckTimeLimit).After(time.Now()) {
			// -recheckWithTimeLimit is used and the limit is not reached yet:
			return
		}
	}
	t.tracked[id] = nil
}

func (tp *trackedProc) update(metrics Metrics, now time.Time, cerrs *CollectErrors, threads []Thread) {
	// newcounts: resource consumption since last cycle
	newcounts := metrics.Counts
	tp.lastaccum = newcounts.Sub(tp.metrics.Counts)
	tp.metrics = metrics
	tp.lastUpdate = now
	if len(threads) > 1 {
		if tp.threads == nil {
			tp.threads = make(map[ThreadID]trackedThread)
		}
		for _, thr := range threads {
			tt := trackedThread{thr.ThreadName, thr.Counts, Delta{}, now, thr.Wchan}
			if old, ok := tp.threads[thr.ThreadID]; ok {
				tt.latest, tt.accum = thr.Counts.Sub(old.accum), thr.Counts
			}
			tp.threads[thr.ThreadID] = tt
		}
		for id, tt := range tp.threads {
			if tt.lastUpdate != now {
				delete(tp.threads, id)
			}
		}
	} else {
		tp.threads = nil
	}
}

// Update known processes in place. New matches are sampled immediately but
// registered only after the iterator closes successfully.
func (t *Tracker) handleProc(iter Iter, updateTime time.Time, errs *CollectErrors) *candidate {
	procID, err := iter.GetProcID()
	if err != nil {
		if t.debug {
			log.Printf("error getting proc ID for pid %+v: %v", iter.GetPid(), err)
		}
		return nil
	}

	if last, known := t.tracked[procID]; known {
		if last != nil {
			info := IDInfo{ID: procID}
			if t.readMetrics(iter, &info, errs) {
				last.update(info.Metrics, updateTime, errs, info.Threads)
			}
		}
		return nil
	}

	static, err := iter.GetStatic()
	if err != nil {
		if errors.Is(err, errReadStatus) {
			errs.Read++
		}
		if t.debug {
			log.Printf("error reading static details for %+v: %v", procID, err)
		}
		return nil
	}
	matched, group := t.namer.MatchAndName(common.ProcAttributes{
		Name:      static.Name,
		Cmdline:   static.Cmdline,
		Cgroups:   static.Cgroups,
		Username:  t.lookupUid(static.EffectiveUID),
		PID:       procID.Pid,
		StartTime: static.StartTime,
	})
	if !matched && !t.trackChildren {
		return nil
	}
	c := &candidate{IDInfo: IDInfo{ID: procID, Static: static}, matched: matched, group: group}
	if stable, ok := iter.(interface{ CurrentProc() Proc }); !matched && ok {
		c.source = stable.CurrentProc()
	} else if !t.readMetrics(iter, &c.IDInfo, errs) {
		return nil
	}

	// Remove an earlier identity before cleanup can remove the new PID entry.
	if oldProcID, ok := t.procIds[procID.Pid]; ok {
		delete(t.tracked, oldProcID)
	}
	t.procIds[procID.Pid] = procID
	return c
}

func (t *Tracker) readMetrics(proc Proc, info *IDInfo, cerrs *CollectErrors) bool {
	procID := info.ID
	metrics, softerrors, err := proc.GetMetrics()
	if err != nil {
		if t.debug {
			log.Printf("error reading metrics for %+v: %v", procID, err)
		}
		// This usually happens due to the proc having exited, i.e.
		// we lost the race.  We don't count that as an error.
		if err != ErrProcNotExist {
			cerrs.Read++
		}
		return false
	}

	var threads []Thread
	threads, err = proc.GetThreads()
	if err != nil {
		if t.debug {
			log.Printf("can't read thread metrics for %+v: %v", procID, err)
		}
		softerrors |= 1
	}
	cerrs.Partial += softerrors

	if len(threads) > 0 {
		metrics.Counts.CtxSwitchNonvoluntary, metrics.Counts.CtxSwitchVoluntary = 0, 0
		for _, thread := range threads {
			metrics.Counts.CtxSwitchNonvoluntary += thread.Counts.CtxSwitchNonvoluntary
			metrics.Counts.CtxSwitchVoluntary += thread.Counts.CtxSwitchVoluntary
			metrics.States.Add(thread.States)
		}
	}

	info.Metrics, info.Threads = metrics, threads
	return true
}

// update scans procs and updates metrics for those which are tracked. Processes
// that have gone away get removed from the Tracked map. New processes are
// returned, along with the count of nonfatal errors.
func (t *Tracker) update(procs Iter) ([]*candidate, CollectErrors, error) {
	var newProcs []*candidate
	var colErrs CollectErrors
	var now = time.Now()

	for procs.Next() {
		newProc := t.handleProc(procs, now, &colErrs)
		if newProc != nil {
			newProcs = append(newProcs, newProc)
		}
	}

	err := procs.Close()
	if err != nil {
		return nil, colErrs, fmt.Errorf("Error reading procs: %v", err)
	}

	// Rather than allocating a new map each time to detect procs that have
	// disappeared, we bump the last update time on those that are still
	// present.  Then as a second pass we traverse the map looking for
	// stale procs and removing them.
	for procID, pinfo := range t.tracked {
		if pinfo == nil {
			// TODO is this a bug? we're not tracking the proc so we don't see it go away so ProcIds
			// and Tracked are leaking?
			continue
		}
		if pinfo.lastUpdate != now {
			delete(t.tracked, procID)
			delete(t.procIds, procID.Pid)
		}
	}

	return newProcs, colErrs, nil
}

// Resolve each candidate once, parent first. A failed deferred read must
// not pass a group on to children of a process we could not track.
func (t *Tracker) checkAncestry(c *candidate, pending map[ID]*candidate, errs *CollectErrors) {
	delete(pending, c.ID)
	parentID := t.procIds[c.ParentPid]
	if parent, ok := pending[parentID]; ok {
		t.checkAncestry(parent, pending, errs)
	}
	if parent := t.tracked[parentID]; parent != nil {
		if t.debug {
			log.Printf("matched as %q because child of %+v: %+v", parent.groupName, parentID, c.ID)
		}
		t.track(parent.groupName, c, errs)
		return
	}
	if t.debug {
		log.Printf("ignoring unmatched proc with no matched parent: %+v", c.ID)
	}
	t.ignore(c.ID, c.StartTime)
}

func (t *Tracker) lookupUid(uid int) string {
	if name, ok := t.username[uid]; ok {
		return name
	}

	var name string
	uidstr := strconv.Itoa(uid)
	u, err := user.LookupId(uidstr)
	if err != nil {
		name = uidstr
	} else {
		name = u.Username
	}
	t.username[uid] = name
	return name
}

// Update modifies the tracker's internal state based on what it reads from
// iter.  Tracks any new procs the namer wants tracked, and updates
// its metrics for existing tracked procs.  Returns nonfatal errors
// and the status of all tracked procs, or an error if fatal.
func (t *Tracker) Update(iter Iter) (CollectErrors, []Update, error) {
	if t.firstUpdateAt.IsZero() {
		t.firstUpdateAt = time.Now()
	}

	newProcs, colErrs, err := t.update(iter)
	if err != nil {
		return colErrs, nil, err
	}

	// Step 1: track any new proc that should be tracked based on its name and cmdline.
	untracked := make(map[ID]*candidate)
	for _, c := range newProcs {
		if c.matched {
			if t.debug {
				log.Printf("matched as %q: %+v", c.group, c.ID)
			}
			t.track(c.group, c, &colErrs)
		} else {
			untracked[c.ID] = c
		}
	}

	// Step 2: track any untracked new proc that should be tracked because its parent is tracked.
	for _, c := range untracked {
		t.checkAncestry(c, untracked, &colErrs)
	}

	tp := []Update{}
	for _, tproc := range t.tracked {
		if tproc != nil {
			tp = append(tp, tproc.getUpdate())
		}
	}
	return colErrs, tp, nil
}
