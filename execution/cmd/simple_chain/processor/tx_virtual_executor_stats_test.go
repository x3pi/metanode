package processor

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestTxVirtualExecutor_ReadStatsAndWorkerShutdown(t *testing.T) {
	var lock sync.RWMutex
	v := NewTxVirtualExecutor(nil, nil, nil, nil, &lock)

	v.recordReadMaxNs(uint64(15 * time.Millisecond))
	v.recordReadMaxNs(uint64(5 * time.Millisecond))
	v.recordReadMaxNs(uint64(42 * time.Millisecond))
	assert.Equal(t, uint64(42*time.Millisecond), v.readMaxNs.Load())

	v.readCallCount.Add(3)
	v.readEstimateCount.Add(2)
	v.readTimeoutCount.Add(1)
	v.readErrCount.Add(1)
	v.readSlowCount.Add(1)
	v.readTotalNs.Add(uint64(50 * time.Millisecond))

	v.logReadStatsWindow()
	assert.Equal(t, uint64(0), v.readCallCount.Load())
	assert.Equal(t, uint64(0), v.readEstimateCount.Load())
	assert.Equal(t, uint64(0), v.readTimeoutCount.Load())
	assert.Equal(t, uint64(0), v.readErrCount.Load())
	assert.Equal(t, uint64(0), v.readSlowCount.Load())
	assert.Equal(t, uint64(0), v.readTotalNs.Load())
	assert.Equal(t, uint64(0), v.readMaxNs.Load())

	v.startReadTxWorkers(2)
	close(v.readTxRequestChan)

	select {
	case <-v.readStatsDone:
	case <-time.After(2 * time.Second):
		t.Fatal("readStatsDone was not closed after readTxRequestChan closed")
	}
}

