package mvm

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNativeMemoryStatsAndActiveOffChainExecutions(t *testing.T) {
	stats := GetNativeMemoryStats()
	// C++ glibc mallinfo2 / Xapian instance counter must be queryable safely via CGO.
	assert.GreaterOrEqual(t, stats.Hblkhd, uint64(0))
	assert.GreaterOrEqual(t, stats.XapianInstances, uint64(0))
	assert.GreaterOrEqual(t, ActiveOffChainExecutions(), 0)
}

func TestOffChainRPCStats_RecordAndDrain(t *testing.T) {
	var s OffChainRPCStats

	_, ok := s.Drain()
	assert.False(t, ok, "idle window should return ok=false")

	assert.False(t, s.Record(false, nil, 10*time.Millisecond, 200*time.Millisecond))
	assert.True(t, s.Record(true, errors.New("boom"), 250*time.Millisecond, 200*time.Millisecond))
	s.RecordTimeout()

	snap, ok := s.Drain()
	require.True(t, ok)
	assert.Equal(t, uint64(1), snap.Calls)
	assert.Equal(t, uint64(1), snap.Estimates)
	assert.Equal(t, uint64(1), snap.Timeouts)
	assert.Equal(t, uint64(1), snap.Errors)
	assert.Equal(t, uint64(1), snap.Slow)
	assert.Equal(t, 130*time.Millisecond, snap.Avg)
	assert.Equal(t, 250*time.Millisecond, snap.Max)

	_, ok = s.Drain()
	assert.False(t, ok, "counters must reset after Drain")
}
