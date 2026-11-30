package mvm

import (
	"sync/atomic"
	"time"
)

// OffChainRPCStats aggregates lock-free latency and error counts for off-chain MVM RPC calls.
type OffChainRPCStats struct {
	calls     atomic.Uint64
	estimates atomic.Uint64
	timeouts  atomic.Uint64
	errs      atomic.Uint64
	slow      atomic.Uint64
	totalNs   atomic.Uint64
	maxNs     atomic.Uint64
}

// OffChainRPCSnapshot holds aggregated counters drained from one reporting window.
type OffChainRPCSnapshot struct {
	Calls     uint64
	Estimates uint64
	Timeouts  uint64
	Errors    uint64
	Slow      uint64
	Avg       time.Duration
	Max       time.Duration
}

// Record records a single completed off-chain call and returns true if it exceeded slowThreshold.
func (s *OffChainRPCStats) Record(isEstimate bool, err error, dur time.Duration, slowThreshold time.Duration) bool {
	if isEstimate {
		s.estimates.Add(1)
	} else {
		s.calls.Add(1)
	}
	if err != nil {
		s.errs.Add(1)
	}
	ns := uint64(0)
	if dur > 0 {
		ns = uint64(dur.Nanoseconds())
	}
	s.totalNs.Add(ns)
	s.recordMaxNs(ns)
	if slowThreshold > 0 && dur > slowThreshold {
		s.slow.Add(1)
		return true
	}
	return false
}

// RecordTimeout increments the overload/timeout counter when a call fails admission.
func (s *OffChainRPCStats) RecordTimeout() {
	s.timeouts.Add(1)
}

func (s *OffChainRPCStats) recordMaxNs(ns uint64) {
	for {
		old := s.maxNs.Load()
		if ns <= old || s.maxNs.CompareAndSwap(old, ns) {
			return
		}
	}
}

// Drain resets counters atomically and returns the window snapshot (ok=false when idle).
func (s *OffChainRPCStats) Drain() (OffChainRPCSnapshot, bool) {
	calls := s.calls.Swap(0)
	estimates := s.estimates.Swap(0)
	timeouts := s.timeouts.Swap(0)
	errs := s.errs.Swap(0)
	slow := s.slow.Swap(0)
	totalNs := s.totalNs.Swap(0)
	maxNs := s.maxNs.Swap(0)

	executed := calls + estimates
	if executed == 0 && timeouts == 0 && errs == 0 {
		return OffChainRPCSnapshot{}, false
	}
	var avgDur time.Duration
	if executed > 0 {
		avgDur = time.Duration(totalNs / executed)
	}
	return OffChainRPCSnapshot{
		Calls:     calls,
		Estimates: estimates,
		Timeouts:  timeouts,
		Errors:    errs,
		Slow:      slow,
		Avg:       avgDur.Round(time.Microsecond),
		Max:       time.Duration(maxNs).Round(time.Microsecond),
	}, true
}

