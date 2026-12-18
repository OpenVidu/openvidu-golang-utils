package monitor

import (
	"errors"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/mackerelio/go-osstat/cpu"
)

// read is one answer of fakeStats: counters, or an error.
type read struct {
	idle, total uint64
	err         error
}

// fakeStats gives its reads in order, then the last one again, and counts the calls.
type fakeStats struct {
	mu    sync.Mutex
	reads []read
	calls int
}

func (f *fakeStats) get() (*cpu.Stats, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.reads[min(f.calls, len(f.reads)-1)]
	f.calls++
	if r.err != nil {
		return nil, r.err
	}
	return &cpu.Stats{Idle: r.idle, Total: r.total}, nil
}

func (f *fakeStats) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// recordingLogger keeps the messages it is given.
type recordingLogger struct {
	mu       sync.Mutex
	messages []string
}

func (l *recordingLogger) add(level, msg string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.messages = append(l.messages, level+" "+msg)
}

func (l *recordingLogger) Infow(msg string, _ ...any)           { l.add("info", msg) }
func (l *recordingLogger) Warnw(msg string, _ error, _ ...any)  { l.add("warn", msg) }
func (l *recordingLogger) Errorw(msg string, _ error, _ ...any) { l.add("error", msg) }

func (l *recordingLogger) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.messages...)
}

// newTestMonitor returns a monitor of 4 CPUs that reads its counters from reads.
func newTestMonitor(reads ...read) (*Monitor, *fakeStats, *recordingLogger) {
	stats, log := &fakeStats{reads: reads}, &recordingLogger{}
	m := NewMonitor(WithLogger(log))
	m.readStats, m.interval, m.numCPU = stats.get, time.Millisecond, 4
	return m, stats, log
}

// samples runs sample once per read, as the goroutine of Start does on every tick.
func samples(reads ...read) (*Monitor, *recordingLogger) {
	m, _, log := newTestMonitor(reads...)
	m.hostCpuIdle.Store(m.numCPU)
	s := sampler{m: m}
	for range reads {
		s.sample()
	}
	return m, log
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !done(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func TestNewMonitor(t *testing.T) {
	m := NewMonitor()
	if got := m.GetHostCpuIdle(); got != 0 {
		t.Errorf("GetHostCpuIdle() before Start = %v, want 0", got)
	}
	if m.interval != time.Second || m.numCPU != float64(runtime.NumCPU()) || m.readStats == nil {
		t.Errorf("defaults: interval %v, numCPU %v, readStats set %v", m.interval, m.numCPU, m.readStats != nil)
	}
	if _, ok := m.logger.(noopLogger); !ok {
		t.Errorf("logger without WithLogger = %T, want noopLogger", m.logger)
	}
}

func TestWithLogger(t *testing.T) {
	log := &recordingLogger{}
	if m := NewMonitor(WithLogger(log)); m.logger != log {
		t.Errorf("logger = %T, want the one given", m.logger)
	}
	if m := NewMonitor(WithLogger(nil)); m.logger == nil {
		t.Error("WithLogger(nil) left no logger")
	}
}

func TestIdleFromTheCountersOfTwoReads(t *testing.T) {
	// 50 idle ticks out of 100, on 4 CPUs: 2 idle CPUs. Then 100 idle out of 100.
	m, log := samples(read{idle: 100, total: 200}, read{idle: 150, total: 300})
	if got := m.GetHostCpuIdle(); got != 2 {
		t.Errorf("GetHostCpuIdle() = %v, want 2", got)
	}
	m, _ = samples(read{idle: 100, total: 200}, read{idle: 150, total: 300}, read{idle: 250, total: 400})
	if got := m.GetHostCpuIdle(); got != 4 {
		t.Errorf("GetHostCpuIdle() after an idle second = %v, want 4", got)
	}
	if got := log.all(); len(got) != 0 {
		t.Errorf("logged %v, want nothing", got)
	}
}

func TestTheFirstReadIsOnlyTheBaseline(t *testing.T) {
	m, _ := samples(read{idle: 0, total: 100})
	if got := m.GetHostCpuIdle(); got != 4 {
		t.Errorf("GetHostCpuIdle() after one read = %v, want every CPU (4)", got)
	}
}

func TestCountersThatDoNotAdvanceOrGoBackAreNotCompared(t *testing.T) {
	for _, c := range []struct {
		name  string
		reads []read
		want  float64
	}{
		{"total does not advance", []read{{idle: 100, total: 200}, {idle: 150, total: 300}, {idle: 150, total: 300}}, 2},
		// The read that goes back is the new baseline: the next one is compared with it.
		{"total goes back", []read{{idle: 100, total: 200}, {idle: 150, total: 300}, {idle: 10, total: 100}, {idle: 85, total: 200}}, 3},
		{"idle goes back", []read{{idle: 100, total: 200}, {idle: 150, total: 300}, {idle: 120, total: 400}}, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			m, _ := samples(c.reads...)
			if got := m.GetHostCpuIdle(); got != c.want {
				t.Errorf("GetHostCpuIdle() = %v, want %v", got, c.want)
			}
		})
	}
}

func TestIdleIsNeverAboveTheNumberOfCPUs(t *testing.T) {
	m, _ := samples(read{idle: 100, total: 200}, read{idle: 300, total: 300})
	if got := m.GetHostCpuIdle(); got != 4 {
		t.Errorf("GetHostCpuIdle() = %v, want 4", got)
	}
}

func TestAFailedFirstReadIsNotABaseline(t *testing.T) {
	// Before the fix, the nil baseline of a failed first read panicked on the next one.
	failed := errors.New("no /proc/stat")
	m, log := samples(read{err: failed}, read{idle: 100, total: 200}, read{idle: 125, total: 300})
	if got := m.GetHostCpuIdle(); got != 1 {
		t.Errorf("GetHostCpuIdle() = %v, want 1", got)
	}
	if want := []string{"error failed retrieving host CPU stats", "info retrieving host CPU stats again"}; !slices.Equal(log.all(), want) {
		t.Errorf("logged %v, want %v", log.all(), want)
	}
}

func TestFailedReadsKeepTheLastValueAndAreLoggedOnce(t *testing.T) {
	failed := errors.New("no /proc/stat")
	m, log := samples(read{idle: 100, total: 200}, read{idle: 150, total: 300}, read{err: failed}, read{err: failed}, read{err: failed})
	if got := m.GetHostCpuIdle(); got != 2 {
		t.Errorf("GetHostCpuIdle() while reads fail = %v, want the last value, 2", got)
	}
	if want := []string{"error failed retrieving host CPU stats"}; !slices.Equal(log.all(), want) {
		t.Errorf("logged %v, want %v", log.all(), want)
	}
}

func TestStartMeasuresUntilStop(t *testing.T) {
	m, stats, log := newTestMonitor(read{idle: 100, total: 200}, read{idle: 150, total: 300})
	m.Start()
	// Every CPU counts as idle from the moment Start returns, not 0.
	if got := m.GetHostCpuIdle(); got != 4 && got != 2 {
		t.Errorf("GetHostCpuIdle() right after Start = %v, want 4 (or already 2)", got)
	}
	waitFor(t, "a measurement", func() bool { return m.GetHostCpuIdle() == 2 })
	m.Stop()

	calls := stats.count()
	time.Sleep(20 * m.interval)
	if got := stats.count(); got != calls {
		t.Errorf("%d reads after Stop returned", got-calls)
	}
	if want := []string{"info host CPU monitor stopped"}; !slices.Equal(log.all(), want) {
		t.Errorf("logged %v, want %v", log.all(), want)
	}
}

func TestStartTwiceRunsOneGoroutine(t *testing.T) {
	m, stats, _ := newTestMonitor(read{idle: 100, total: 200})
	m.Start()
	m.Start()
	m.Stop()
	// A second goroutine, which Stop would not know about, would still be reading.
	calls := stats.count()
	time.Sleep(20 * m.interval)
	if got := stats.count(); got != calls {
		t.Errorf("%d reads after Stop returned", got-calls)
	}
}

func TestStopWithoutStartAndTwice(t *testing.T) {
	m, _, log := newTestMonitor(read{idle: 100, total: 200})
	m.Stop() // Should not panic, nor block
	m.Start()
	m.Stop()
	m.Stop()
	if want := []string{"info host CPU monitor stopped"}; !slices.Equal(log.all(), want) {
		t.Errorf("logged %v, want %v", log.all(), want)
	}
}

func TestStartAgainAfterStop(t *testing.T) {
	m, stats, _ := newTestMonitor(read{idle: 100, total: 200}, read{idle: 150, total: 300})
	m.Start()
	m.Stop()
	calls := stats.count()
	m.Start()
	defer m.Stop()
	waitFor(t, "reads after the second Start", func() bool { return stats.count() > calls+1 })
}

func TestConcurrentUse(t *testing.T) {
	// Meant for -race: Start, Stop and GetHostCpuIdle from several goroutines at once. Without
	// the lock, Stop can also wait forever for a goroutine that another Stop already took.
	m, _, _ := newTestMonitor(read{idle: 100, total: 200}, read{idle: 150, total: 300})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				m.Start()
				_ = m.GetHostCpuIdle()
				m.Stop()
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Start and Stop from several goroutines did not end")
	}
	m.Stop()
}

func TestTheCountersOfThisHost(t *testing.T) {
	if _, err := cpu.Get(); err != nil {
		t.Skipf("no CPU counters on %s: %v", runtime.GOOS, err)
	}
	log := &recordingLogger{}
	m := NewMonitor(WithLogger(log))
	m.interval = 50 * time.Millisecond
	m.Start()
	// Wait for a measurement: busy enough that some CPU is not idle for a whole interval.
	waitFor(t, "a measurement", func() bool {
		for start := time.Now(); time.Since(start) < m.interval; {
		}
		return m.GetHostCpuIdle() < m.numCPU
	})
	m.Stop()

	if idle := m.GetHostCpuIdle(); idle < 0 || idle > m.numCPU {
		t.Errorf("GetHostCpuIdle() = %v; want a value in [0, %v]", idle, m.numCPU)
	}
	if want := []string{"info host CPU monitor stopped"}; !slices.Equal(log.all(), want) {
		t.Errorf("logged %v, want %v", log.all(), want)
	}
}
