package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadProcMemBreakdownAndRSS(t *testing.T) {
	memInfo, err := readProcMemBreakdown()
	require.NoError(t, err)
	assert.Greater(t, memInfo.RssKB, uint64(0))
	assert.Greater(t, memInfo.AnonKB, uint64(0))
	assert.Greater(t, memInfo.FDs, 0)

	rssKB, err := readProcessRSSKB()
	require.NoError(t, err)
	assert.Greater(t, rssKB, uint64(0))
}

