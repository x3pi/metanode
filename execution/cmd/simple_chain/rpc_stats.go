package main

import (
	"sync"
	"time"

	"github.com/meta-node-blockchain/meta-node/pkg/logger"
	"github.com/meta-node-blockchain/meta-node/pkg/mvm"
)

const httpOffChainSlowThreshold = 200 * time.Millisecond

var (
	httpOffChainStats     mvm.OffChainRPCStats
	httpOffChainStatsOnce sync.Once
)

func recordHTTPOffChainRPC(isEstimate bool, err error, dur time.Duration) {
	httpOffChainStatsOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(60 * time.Second)
			defer ticker.Stop()
			var prevHits, prevMisses, prevCoalesced uint64
			for range ticker.C {
				snap, ok := httpOffChainStats.Drain()
				if !ok {
					continue
				}
				curHits := globalEthCallCacheHits.Load()
				curMisses := globalEthCallCacheMisses.Load()
				curCoalesced := globalEthCallCacheCoalesced.Load()
				logger.Info("[HTTP-RPC-STATS] window=60s calls=%d estimateGas=%d errors=%d slow(>200ms)=%d avg=%v max=%v active=%d cacheHit=%d cacheMiss=%d coalesced=%d",
					snap.Calls, snap.Estimates, snap.Errors, snap.Slow, snap.Avg, snap.Max, mvm.ActiveOffChainExecutions(),
					curHits-prevHits, curMisses-prevMisses, curCoalesced-prevCoalesced)
				prevHits, prevMisses, prevCoalesced = curHits, curMisses, curCoalesced
			}
		}()
	})
	if httpOffChainStats.Record(isEstimate, err, dur, httpOffChainSlowThreshold) {
		logger.Warn("[PERF] Slow HTTP off-chain RPC: isEstimate=%v dur=%v active=%d",
			isEstimate, dur.Round(time.Millisecond), mvm.ActiveOffChainExecutions())
	}
}
