package mvm

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestNativeMemoryStatsAndActiveOffChainExecutions(t *testing.T) {
	stats := GetNativeMemoryStats()
	// C++ glibc mallinfo2 / Xapian instance counter must be queryable safely via CGO.
	assert.GreaterOrEqual(t, stats.XapianInstances, uint64(0))
	assert.GreaterOrEqual(t, ActiveOffChainExecutions(), 0)
}

