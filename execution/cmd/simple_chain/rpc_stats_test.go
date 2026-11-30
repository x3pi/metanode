package main

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecordHTTPOffChainRPC(t *testing.T) {
	// Drain any prior window state before testing.
	_, _ = httpOffChainStats.Drain()

	recordHTTPOffChainRPC(false, nil, 12*time.Millisecond)
	recordHTTPOffChainRPC(true, errors.New("revert"), 250*time.Millisecond)

	snap, ok := httpOffChainStats.Drain()
	require.True(t, ok)
	assert.Equal(t, uint64(1), snap.Calls)
	assert.Equal(t, uint64(1), snap.Estimates)
	assert.Equal(t, uint64(1), snap.Errors)
	assert.Equal(t, uint64(1), snap.Slow)
	assert.Equal(t, 250*time.Millisecond, snap.Max)
}

