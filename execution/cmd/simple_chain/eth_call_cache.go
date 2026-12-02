package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"golang.org/x/sync/singleflight"

	mt_common "github.com/meta-node-blockchain/meta-node/pkg/common"
	mt_proto "github.com/meta-node-blockchain/meta-node/pkg/proto"
	"github.com/meta-node-blockchain/meta-node/pkg/utils"
	mt_types "github.com/meta-node-blockchain/meta-node/types"
)

const (
	defaultEthCallCacheMaxBytes  = 4 << 20  // 4 MiB total cap across cached responses
	defaultEthCallCacheMaxEntry  = 64 << 10 // 64 KiB cap per cached response
	ethCallCacheKeyOverheadBytes = 128      // approximate map/struct overhead per entry
)

// Global atomic counters for 60s [HTTP-RPC-STATS] reporting across MetaAPI instances.
var (
	globalEthCallCacheHits      atomic.Uint64
	globalEthCallCacheMisses    atomic.Uint64
	globalEthCallCacheCoalesced atomic.Uint64
)

type ethCallCacheKey struct {
	stateRoot common.Hash
	blockNum  uint64
	timestamp uint64
	inputHash common.Hash
}

type ethCallCacheEntry struct {
	data     []byte
	reverted bool
}

// ethCallCache is a bounded-memory, block-scoped read cache with singleflight coalescing for eth_call.
//
// Invariants:
//   - Only deterministic execution outcomes (success or EVM ExecutionReverted) are cached; Go/DB errors
//     (e.g. transient missing trie node) are never cached.
//   - cacheMu is only held for fast in-memory map lookups/inserts — never across MVM execution or DB I/O.
//   - Callers wait on singleflight.DoChan with select on ctx.Done() so a cancelled caller returns promptly
//     without aborting the shared in-flight execution for other waiters.
type ethCallCache struct {
	mu            sync.RWMutex
	entries       map[ethCallCacheKey]ethCallCacheEntry
	totalBytes    int
	maxTotalBytes int
	maxEntryBytes int

	// Track active "latest" head so advancing to a new block flushes stale latest entries immediately.
	latestBlockNum  uint64
	latestStateRoot common.Hash

	sf singleflight.Group

	hits      atomic.Uint64
	misses    atomic.Uint64
	coalesced atomic.Uint64
}

func newEthCallCache(maxTotalBytes, maxEntryBytes int) *ethCallCache {
	if maxTotalBytes <= 0 {
		maxTotalBytes = defaultEthCallCacheMaxBytes
	}
	if maxEntryBytes <= 0 {
		maxEntryBytes = defaultEthCallCacheMaxEntry
	}
	return &ethCallCache{
		entries:       make(map[ethCallCacheKey]ethCallCacheEntry),
		maxTotalBytes: maxTotalBytes,
		maxEntryBytes: maxEntryBytes,
	}
}

func isSystemCallContract(to common.Address) bool {
	return to == mt_common.VALIDATOR_CONTRACT_ADDRESS ||
		to == mt_common.GATEWAY_CONTRACT_ADDRESS ||
		to == utils.GetAddressSelector(mt_common.IDENTIFIER_STAKE)
}

func buildEthCallInputHash(tx mt_types.Transaction) common.Hash {
	h := sha256.New()
	var u64 [8]byte
	h.Write(tx.ProtoHash().Bytes())
	h.Write(tx.Hash().Bytes())
	h.Write(tx.FromAddress().Bytes())
	h.Write(tx.ToAddress().Bytes())
	if amt := tx.Amount(); amt != nil {
		b := amt.Bytes()
		binary.BigEndian.PutUint64(u64[:], uint64(len(b)))
		h.Write(u64[:])
		h.Write(b)
	}
	binary.BigEndian.PutUint64(u64[:], tx.MaxGas())
	h.Write(u64[:])
	binary.BigEndian.PutUint64(u64[:], tx.MaxGasPrice())
	h.Write(u64[:])
	if tx.GetReadOnly() {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}
	rel := tx.RelatedAddresses()
	binary.BigEndian.PutUint64(u64[:], uint64(len(rel)))
	h.Write(u64[:])
	for _, addr := range rel {
		h.Write(addr.Bytes())
	}
	if tx.IsCallContract() && tx.CallData() != nil {
		in := tx.CallData().Input()
		binary.BigEndian.PutUint64(u64[:], uint64(len(in)))
		h.Write(u64[:])
		h.Write(in)
	} else if tx.IsDeployContract() && tx.DeployData() != nil {
		code := tx.DeployData().Code()
		binary.BigEndian.PutUint64(u64[:], uint64(len(code)))
		h.Write(u64[:])
		h.Write(code)
	}
	return common.BytesToHash(h.Sum(nil))
}

func (c *ethCallCache) get(key ethCallCacheKey) (ethCallCacheEntry, bool) {
	c.mu.RLock()
	e, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok {
		return ethCallCacheEntry{}, false
	}
	return ethCallCacheEntry{
		data:     append([]byte(nil), e.data...),
		reverted: e.reverted,
	}, true
}

func (c *ethCallCache) put(key ethCallCacheKey, entry ethCallCacheEntry, isLatest bool) {
	entrySize := len(entry.data) + ethCallCacheKeyOverheadBytes
	if len(entry.data) > c.maxEntryBytes || entrySize > c.maxTotalBytes {
		return
	}

	copied := ethCallCacheEntry{
		data:     append([]byte(nil), entry.data...),
		reverted: entry.reverted,
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if isLatest {
		if key.blockNum < c.latestBlockNum {
			// Slow call finished after a newer block already became latest: don't waste cache budget.
			return
		}
		if key.blockNum > c.latestBlockNum || (key.blockNum == c.latestBlockNum && key.stateRoot != c.latestStateRoot) {
			clear(c.entries)
			c.totalBytes = 0
			c.latestBlockNum = key.blockNum
			c.latestStateRoot = key.stateRoot
		}
	}

	if old, exists := c.entries[key]; exists {
		c.totalBytes -= len(old.data) + ethCallCacheKeyOverheadBytes
	}
	for c.totalBytes+entrySize > c.maxTotalBytes && len(c.entries) > 0 {
		for k, v := range c.entries {
			delete(c.entries, k)
			c.totalBytes -= len(v.data) + ethCallCacheKeyOverheadBytes
			if c.totalBytes < 0 {
				c.totalBytes = 0
			}
			break
		}
	}
	c.entries[key] = copied
	c.totalBytes += entrySize
}

func (k ethCallCacheKey) sfKey() string {
	return fmt.Sprintf("%x:%d:%d:%x", k.stateRoot[:8], k.blockNum, k.timestamp, k.inputHash[:])
}

// execOrGet returns a cached eth_call result or coalesces concurrent identical misses via singleflight.
// Go/infrastructure errors (err != nil or rs == nil) are never cached.
func (c *ethCallCache) execOrGet(
	ctx context.Context,
	key ethCallCacheKey,
	isLatest bool,
	execFn func() (mt_types.ExecuteSCResult, error),
) (ethCallCacheEntry, error) {
	if e, ok := c.get(key); ok {
		c.hits.Add(1)
		globalEthCallCacheHits.Add(1)
		return e, nil
	}

	ch := c.sf.DoChan(key.sfKey(), func() (interface{}, error) {
		if e, ok := c.get(key); ok {
			c.hits.Add(1)
			globalEthCallCacheHits.Add(1)
			return e, nil
		}
		c.misses.Add(1)
		globalEthCallCacheMisses.Add(1)

		rs, err := execFn()
		if err != nil {
			return nil, err
		}
		if rs == nil {
			return nil, fmt.Errorf("ExecuteSCResult is nil, cannot process call")
		}
		entry := ethCallCacheEntry{
			data:     append([]byte(nil), rs.Return()...),
			reverted: rs.Exception() == mt_proto.EXCEPTION_ERR_EXECUTION_REVERTED,
		}
		c.put(key, entry, isLatest)
		return entry, nil
	})

	select {
	case <-ctx.Done():
		return ethCallCacheEntry{}, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return ethCallCacheEntry{}, res.Err
		}
		if res.Shared {
			c.coalesced.Add(1)
			globalEthCallCacheCoalesced.Add(1)
		}
		entry := res.Val.(ethCallCacheEntry)
		return ethCallCacheEntry{
			data:     append([]byte(nil), entry.data...),
			reverted: entry.reverted,
		}, nil
	}
}
