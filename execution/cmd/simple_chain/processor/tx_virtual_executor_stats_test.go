package processor

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTxVirtualExecutor_ReadStatsAndWorkerShutdown(t *testing.T) {
	var lock sync.RWMutex
	v := NewTxVirtualExecutor(nil, nil, nil, nil, &lock)

	v.rpcStats.Record(false, nil, 15*time.Millisecond, 200*time.Millisecond)
	v.rpcStats.Record(true, nil, 42*time.Millisecond, 200*time.Millisecond)
	v.rpcStats.RecordTimeout()

	snap, ok := v.rpcStats.Drain()
	require.True(t, ok)
	assert.Equal(t, uint64(1), snap.Calls)
	assert.Equal(t, uint64(1), snap.Estimates)
	assert.Equal(t, uint64(1), snap.Timeouts)
	assert.Equal(t, 42*time.Millisecond, snap.Max)

	v.logReadStatsWindow()
	_, ok = v.rpcStats.Drain()
	assert.False(t, ok)

	v.startReadTxWorkers(2)
	close(v.readTxRequestChan)

	select {
	case <-v.readStatsDone:
	case <-time.After(2 * time.Second):
		t.Fatal("readStatsDone was not closed after readTxRequestChan closed")
	}
}
