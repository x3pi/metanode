package network

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLogHandlerErrorRateLimited_AggregatesPerIPAndCommand(t *testing.T) {
	s := &SocketServer{}
	errMissing := errors.New("command not found")

	// First occurrence logs immediately and initializes state with suppressed=0.
	s.logHandlerErrorRateLimited(1, "116.109.185.106:51001", "SendTransactionWithDeviceKey", errMissing)
	key := "116.109.185.106|SendTransactionWithDeviceKey"

	s.errLogMu.Lock()
	entry, ok := s.errLogState[key]
	s.errLogMu.Unlock()
	require.True(t, ok)
	assert.False(t, entry.lastLogged.IsZero())
	assert.Equal(t, 0, entry.suppressed)

	// Reconnects from different ephemeral ports on the same IP and command are suppressed within window.
	s.logHandlerErrorRateLimited(2, "116.109.185.106:51002", "SendTransactionWithDeviceKey", errMissing)
	s.logHandlerErrorRateLimited(3, "116.109.185.106:51003", "SendTransactionWithDeviceKey", errMissing)
	s.logHandlerErrorRateLimited(4, "116.109.185.106:51004", "SendTransactionWithDeviceKey", errMissing)

	// Different command uses a separate rate-limit bucket.
	s.logHandlerErrorRateLimited(1, "116.109.185.106:51005", "OtherCmd", errMissing)

	s.errLogMu.Lock()
	assert.Equal(t, 3, s.errLogState[key].suppressed)
	assert.Equal(t, 0, s.errLogState["116.109.185.106|OtherCmd"].suppressed)
	// Fast-forward past window to verify counter resets cleanly on next log.
	expired := s.errLogState[key]
	expired.lastLogged = time.Now().Add(-handlerErrLogWindow - time.Second)
	s.errLogState[key] = expired
	s.errLogMu.Unlock()

	s.logHandlerErrorRateLimited(1, "116.109.185.106:51006", "SendTransactionWithDeviceKey", errMissing)

	s.errLogMu.Lock()
	assert.Equal(t, 0, s.errLogState[key].suppressed)
	s.errLogMu.Unlock()

	// Verify InitConnectionTimeout shares the exact same IP rate limiter bucketed by event key.
	s.logIPRateLimitedWarn("116.109.185.106:59001", "InitConnectionTimeout", "timeout from %s", "116.109.185.106:59001")
	s.logIPRateLimitedWarn("116.109.185.106:59002", "InitConnectionTimeout", "timeout from %s", "116.109.185.106:59002")
	s.errLogMu.Lock()
	assert.Equal(t, 1, s.errLogState["116.109.185.106|InitConnectionTimeout"].suppressed)
	s.errLogMu.Unlock()
}

func TestLogHandlerErrorRateLimited_BoundsCardinality(t *testing.T) {
	s := &SocketServer{}
	errTest := errors.New("bad cmd")
	for i := 0; i < 1030; i++ {
		s.logHandlerErrorRateLimited(0, fmt.Sprintf("10.0.%d.%d:1234", i/256, i%256), "Cmd", errTest)
	}
	s.errLogMu.Lock()
	n := len(s.errLogState)
	s.errLogMu.Unlock()
	assert.LessOrEqual(t, n, 1025)
}

