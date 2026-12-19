package monitor

import (
	"context"
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mackerelio/go-osstat/cpu"
)

// Logger defines the logging interface used by the monitor package.
// It is compatible with livekit/protocol/logger and other structured loggers.
type Logger interface {
	Infow(msg string, keysAndValues ...any)
	Warnw(msg string, err error, keysAndValues ...any)
	Errorw(msg string, err error, keysAndValues ...any)
}

// noopLogger discards all log output.
type noopLogger struct{}

func (noopLogger) Infow(string, ...any)         {}
func (noopLogger) Warnw(string, error, ...any)  {}
func (noopLogger) Errorw(string, error, ...any) {}

// atomicFloat64 is an atomic float64 value using uint64 bit representation.
type atomicFloat64 struct {
	v atomic.Uint64
}

func (f *atomicFloat64) Store(val float64) {
	f.v.Store(math.Float64bits(val))
}

func (f *atomicFloat64) Load() float64 {
	return math.Float64frombits(f.v.Load())
}

// Monitor tracks host resource metrics.
type Monitor struct {
	hostCpuIdle atomicFloat64
	logger      Logger

	// Where the CPU counters of the host come from, how often, and how many CPUs this process
	// can use. NewMonitor sets them; the tests replace them.
	readStats func() (*cpu.Stats, error)
	interval  time.Duration
	numCPU    float64

	// The goroutine of Start, while it runs.
	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

// Option configures a Monitor.
type Option func(*Monitor)

// WithLogger sets a custom logger. If not provided, logging is disabled.
func WithLogger(l Logger) Option {
	return func(m *Monitor) {
		if l != nil {
			m.logger = l
		}
	}
}

// NewMonitor creates and returns a new Monitor instance.
func NewMonitor(opts ...Option) *Monitor {
	m := &Monitor{
		logger:    noopLogger{},
		readStats: cpu.Get,
		interval:  time.Second,
		numCPU:    float64(runtime.NumCPU()),
	}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

// GetHostCpuIdle returns the latest measured host CPU idle value: the share of idle time of
// the whole host over the last second, times the CPUs that this process can use, from 0 to
// runtime.NumCPU(). It is what LiveKit measures with node_stats.host_cpu.
//
// It is 0 before Start, and runtime.NumCPU() from Start until the first measurement, a
// second later. While the counters of the host cannot be read, it keeps the last value.
func (m *Monitor) GetHostCpuIdle() float64 {
	return m.hostCpuIdle.Load()
}

// Start begins host CPU monitoring in a background goroutine. It does nothing if the
// monitoring is already running. Start and Stop can be called from any goroutine, and
// Start again after Stop.
func (m *Monitor) Start() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	m.cancel, m.done = cancel, done
	// Stored here and not by the goroutine, so that GetHostCpuIdle never returns the 0 of
	// "not started" once Start has returned.
	m.hostCpuIdle.Store(m.numCPU)
	go func() {
		defer close(done)
		m.monitorHostCpu(ctx)
	}()
}

// Stop terminates the background monitoring goroutine started by Start, and returns once
// it has ended. It is safe to call even if Start was never called, and more than once.
func (m *Monitor) Stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cancel == nil {
		return
	}
	m.cancel()
	<-m.done
	m.cancel, m.done = nil, nil
}

// monitorHostCpu measures host CPU idle every interval until the context is cancelled.
func (m *Monitor) monitorHostCpu(ctx context.Context) {
	s := sampler{m: m}
	s.sample() // the first read is only the baseline of the first measurement

	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			m.logger.Infow("host CPU monitor stopped")
			return
		case <-ticker.C:
			s.sample()
		}
	}
}

// sampler is the state of one run of monitorHostCpu.
type sampler struct {
	m       *Monitor
	prev    *cpu.Stats // the last read of the counters, nil until one succeeds
	failing bool       // whether the last read failed
}

// sample reads the CPU counters of the host and stores the idle CPUs since the previous read.
func (s *sampler) sample() {
	next, err := s.m.readStats()
	if err != nil {
		// Logged once per run of failures, not every second.
		if !s.failing {
			s.m.logger.Errorw("failed retrieving host CPU stats", err)
			s.failing = true
		}
		return
	}
	if s.failing {
		s.m.logger.Infow("retrieving host CPU stats again")
		s.failing = false
	}

	prev := s.prev
	s.prev = next
	// Without a previous read there is nothing to compare with yet. Counters that did not
	// advance, or went back, are not compared either: this read is the new baseline.
	if prev == nil || next.Total <= prev.Total || next.Idle < prev.Idle {
		return
	}
	idle := s.m.numCPU * float64(next.Idle-prev.Idle) / float64(next.Total-prev.Total)
	// Idle time is part of the total, so idle cannot exceed numCPU but for kernel counter quirks.
	s.m.hostCpuIdle.Store(math.Min(s.m.numCPU, idle))
}
