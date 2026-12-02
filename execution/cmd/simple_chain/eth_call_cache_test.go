package main

import (
	"context"
	"errors"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mt_common "github.com/meta-node-blockchain/meta-node/pkg/common"
	mt_proto "github.com/meta-node-blockchain/meta-node/pkg/proto"
	"github.com/meta-node-blockchain/meta-node/pkg/transaction"
	"github.com/meta-node-blockchain/meta-node/pkg/utils"
	mt_types "github.com/meta-node-blockchain/meta-node/types"
)

type fakeCallSCResult struct {
	mt_types.ExecuteSCResult
	ret []byte
	exc mt_proto.EXCEPTION
}

func (f *fakeCallSCResult) Return() []byte                { return f.ret }
func (f *fakeCallSCResult) Exception() mt_proto.EXCEPTION { return f.exc }

func TestEthCallCache_HitMissAndBlockFlush(t *testing.T) {
	c := newEthCallCache(1<<20, 64<<10)
	var execCount atomic.Int32

	key1 := ethCallCacheKey{
		stateRoot: common.HexToHash("0x1111"),
		blockNum:  100,
		timestamp: 1700000000,
		inputHash: common.HexToHash("0xaaaa"),
	}

	execFn := func(out []byte) func() (mt_types.ExecuteSCResult, error) {
		return func() (mt_types.ExecuteSCResult, error) {
			execCount.Add(1)
			return &fakeCallSCResult{ret: out, exc: mt_proto.EXCEPTION_NONE}, nil
		}
	}

	// First call: miss -> executes
	e1, err := c.execOrGet(context.Background(), key1, true, execFn([]byte{1, 2, 3}))
	require.NoError(t, err)
	assert.Equal(t, []byte{1, 2, 3}, e1.data)
	assert.False(t, e1.reverted)
	assert.Equal(t, int32(1), execCount.Load())

	// Second call with same key: hit -> does NOT re-execute
	e2, err := c.execOrGet(context.Background(), key1, true, execFn([]byte{9, 9, 9}))
	require.NoError(t, err)
	assert.Equal(t, []byte{1, 2, 3}, e2.data)
	assert.Equal(t, int32(1), execCount.Load())
	assert.Equal(t, uint64(1), c.hits.Load())
	assert.Equal(t, uint64(1), c.misses.Load())

	// Advance blockNum on latest: flushes old entries and executes new block
	key2 := key1
	key2.blockNum = 101
	key2.stateRoot = common.HexToHash("0x2222")
	e3, err := c.execOrGet(context.Background(), key2, true, execFn([]byte{4, 5, 6}))
	require.NoError(t, err)
	assert.Equal(t, []byte{4, 5, 6}, e3.data)
	assert.Equal(t, int32(2), execCount.Load())

	// Old key1 should have been flushed when latest advanced
	_, ok := c.get(key1)
	assert.False(t, ok, "old latest block entry must be flushed on new block")
}

func TestEthCallCache_CachesRevertButNeverCachesGoErrors(t *testing.T) {
	c := newEthCallCache(1<<20, 64<<10)
	var execCount atomic.Int32

	// 1. Go error (e.g. missing trie node during async flush) must NOT be cached
	keyErr := ethCallCacheKey{stateRoot: common.HexToHash("0x10"), blockNum: 10, inputHash: common.HexToHash("0x01")}
	_, err := c.execOrGet(context.Background(), keyErr, true, func() (mt_types.ExecuteSCResult, error) {
		execCount.Add(1)
		return nil, errors.New("missing trie node")
	})
	require.Error(t, err)
	assert.Equal(t, int32(1), execCount.Load())

	// Second call succeeds instead of returning cached Go error
	e, err := c.execOrGet(context.Background(), keyErr, true, func() (mt_types.ExecuteSCResult, error) {
		execCount.Add(1)
		return &fakeCallSCResult{ret: []byte{0x42}, exc: mt_proto.EXCEPTION_NONE}, nil
	})
	require.NoError(t, err)
	assert.Equal(t, []byte{0x42}, e.data)
	assert.Equal(t, int32(2), execCount.Load())

	// 2. Deterministic EVM revert IS cached
	keyRev := ethCallCacheKey{stateRoot: common.HexToHash("0x10"), blockNum: 10, inputHash: common.HexToHash("0x02")}
	eRev1, err := c.execOrGet(context.Background(), keyRev, true, func() (mt_types.ExecuteSCResult, error) {
		execCount.Add(1)
		return &fakeCallSCResult{ret: []byte{0x08, 0xc3}, exc: mt_proto.EXCEPTION_ERR_EXECUTION_REVERTED}, nil
	})
	require.NoError(t, err)
	assert.True(t, eRev1.reverted)
	assert.Equal(t, int32(3), execCount.Load())

	eRev2, err := c.execOrGet(context.Background(), keyRev, true, func() (mt_types.ExecuteSCResult, error) {
		execCount.Add(1)
		return nil, errors.New("should not run")
	})
	require.NoError(t, err)
	assert.True(t, eRev2.reverted)
	assert.Equal(t, []byte{0x08, 0xc3}, eRev2.data)
	assert.Equal(t, int32(3), execCount.Load())
}

func TestEthCallCache_ByteBoundsAndMaxEntrySize(t *testing.T) {
	// Max total = 512 bytes, max entry = 200 bytes
	c := newEthCallCache(512, 200)
	var execCount atomic.Int32

	// Oversized entry (>200 bytes) is returned to caller, NOT cached
	bigKey := ethCallCacheKey{blockNum: 1, inputHash: common.HexToHash("0xb1")}
	e, err := c.execOrGet(context.Background(), bigKey, true, func() (mt_types.ExecuteSCResult, error) {
		execCount.Add(1)
		return &fakeCallSCResult{ret: make([]byte, 250)}, nil
	})
	require.NoError(t, err)
	assert.Len(t, e.data, 250)
	_, ok := c.get(bigKey)
	assert.False(t, ok, "entry > maxEntryBytes must not be cached")

	// Inserting several 150-byte entries (+128 overhead = 278 bytes each) must never exceed 512 bytes
	for i := 0; i < 5; i++ {
		k := ethCallCacheKey{blockNum: 1, inputHash: common.BigToHash(big.NewInt(int64(i + 1)))}
		c.put(k, ethCallCacheEntry{data: make([]byte, 150)}, true)
		c.mu.RLock()
		tb := c.totalBytes
		c.mu.RUnlock()
		assert.LessOrEqual(t, tb, 512, "totalBytes must stay <= maxTotalBytes")
	}
}

func TestEthCallCache_SingleflightCoalescesConcurrentMisses(t *testing.T) {
	c := newEthCallCache(1<<20, 64<<10)
	var execCount atomic.Int32
	gate := make(chan struct{})

	key := ethCallCacheKey{stateRoot: common.HexToHash("0x99"), blockNum: 50, inputHash: common.HexToHash("0xcc")}

	const workers = 32
	var wg sync.WaitGroup
	wg.Add(workers)
	results := make([][]byte, workers)
	errs := make([]error, workers)

	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			e, err := c.execOrGet(context.Background(), key, true, func() (mt_types.ExecuteSCResult, error) {
				execCount.Add(1)
				<-gate
				return &fakeCallSCResult{ret: []byte("ok-result")}, nil
			})
			results[idx] = e.data
			errs[idx] = err
		}(i)
	}

	time.Sleep(30 * time.Millisecond)
	close(gate)
	wg.Wait()

	assert.Equal(t, int32(1), execCount.Load(), "concurrent identical misses must execute exactly once")
	for i := 0; i < workers; i++ {
		require.NoError(t, errs[i])
		assert.Equal(t, []byte("ok-result"), results[i])
	}
}

func TestEthCallCache_CallerCancelDoesNotAbortSingleflight(t *testing.T) {
	c := newEthCallCache(1<<20, 64<<10)
	var execCount atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	key := ethCallCacheKey{stateRoot: common.HexToHash("0x77"), blockNum: 77, inputHash: common.HexToHash("0xdd")}

	ctx1, cancel1 := context.WithCancel(context.Background())
	err1Ch := make(chan error, 1)
	go func() {
		_, err := c.execOrGet(ctx1, key, true, func() (mt_types.ExecuteSCResult, error) {
			execCount.Add(1)
			close(started)
			<-release
			return &fakeCallSCResult{ret: []byte("done")}, nil
		})
		err1Ch <- err
	}()

	<-started

	// Second waiter joins the same singleflight while first waiter cancels its own context
	res2Ch := make(chan ethCallCacheEntry, 1)
	err2Ch := make(chan error, 1)
	go func() {
		e, err := c.execOrGet(context.Background(), key, true, func() (mt_types.ExecuteSCResult, error) {
			execCount.Add(1)
			return &fakeCallSCResult{ret: []byte("should-not-run")}, nil
		})
		res2Ch <- e
		err2Ch <- err
	}()

	time.Sleep(15 * time.Millisecond)
	cancel1()
	assert.ErrorIs(t, <-err1Ch, context.Canceled)

	// Release the shared execution: waiter 2 must still succeed without deadlock
	close(release)
	require.NoError(t, <-err2Ch)
	assert.Equal(t, []byte("done"), (<-res2Ch).data)
	assert.Equal(t, int32(1), execCount.Load())
}

func TestEthCallCache_InputHashDistinguishesGasAndInputs(t *testing.T) {
	from := common.HexToAddress("0x1111")
	to := common.HexToAddress("0x2222")
	cd1, _ := transaction.NewCallData([]byte{0xaa, 0xbb, 0xcc, 0xdd}).Marshal()
	cd2, _ := transaction.NewCallData([]byte{0xaa, 0xbb, 0xcc, 0xee}).Marshal()

	tx1 := transaction.NewTransaction(from, to, big.NewInt(0), 100000, 1, 0, cd1, nil, common.Hash{}, common.Hash{}, 1, 991)
	tx2 := transaction.NewTransaction(from, to, big.NewInt(0), 200000, 1, 0, cd1, nil, common.Hash{}, common.Hash{}, 1, 991)
	tx3 := transaction.NewTransaction(from, to, big.NewInt(0), 100000, 1, 0, cd2, nil, common.Hash{}, common.Hash{}, 1, 991)

	h1 := buildEthCallInputHash(tx1)
	h2 := buildEthCallInputHash(tx2)
	h3 := buildEthCallInputHash(tx3)

	assert.NotEqual(t, h1, h2, "different gasLimit must produce distinct inputHash")
	assert.NotEqual(t, h1, h3, "different calldata must produce distinct inputHash")
	assert.Equal(t, h1, buildEthCallInputHash(tx1), "same tx must be deterministic")
}

func TestIsSystemCallContract(t *testing.T) {
	assert.True(t, isSystemCallContract(mt_common.VALIDATOR_CONTRACT_ADDRESS))
	assert.True(t, isSystemCallContract(mt_common.GATEWAY_CONTRACT_ADDRESS))
	assert.True(t, isSystemCallContract(utils.GetAddressSelector(mt_common.IDENTIFIER_STAKE)))
	assert.False(t, isSystemCallContract(common.HexToAddress("0x1234567890abcdef1234567890abcdef12345678")))
}

func TestEthCallCache_SkipsStaleLatestPut(t *testing.T) {
	c := newEthCallCache(1<<20, 64<<10)

	newKey := ethCallCacheKey{
		stateRoot: common.HexToHash("0x02"),
		blockNum:  200,
		inputHash: common.HexToHash("0xaa"),
	}
	c.put(newKey, ethCallCacheEntry{data: []byte("block-200")}, true)

	// Slow latest call from block 199 finishes after block 200 is already latest: must be ignored.
	staleKey := ethCallCacheKey{
		stateRoot: common.HexToHash("0x01"),
		blockNum:  199,
		inputHash: common.HexToHash("0xbb"),
	}
	c.put(staleKey, ethCallCacheEntry{data: []byte("block-199")}, true)

	_, ok := c.get(staleKey)
	assert.False(t, ok, "stale latest result (blockNum < latestBlockNum) must not be cached")

	e, ok := c.get(newKey)
	assert.True(t, ok)
	assert.Equal(t, []byte("block-200"), e.data)
}

func TestEthCallCache_InputHashCoversProtoFieldsWithSameHash(t *testing.T) {
	from := common.HexToAddress("0x1111")
	to := common.HexToAddress("0x2222")
	cd, _ := transaction.NewCallData([]byte{0xaa, 0xbb, 0xcc, 0xdd}).Marshal()

	// Two transactions sharing the same RawEnvelope (so Hash() is identical) but different
	// GasTipCap / ProtoHash must still produce distinct cache input hashes.
	tx1 := transaction.NewTransaction(from, to, big.NewInt(0), 100000, 1, 0, cd, nil, common.Hash{}, common.Hash{}, 1, 991).(*transaction.Transaction)
	tx2 := transaction.NewTransaction(from, to, big.NewInt(0), 100000, 1, 0, cd, nil, common.Hash{}, common.Hash{}, 1, 991).(*transaction.Transaction)
	tx1.SetRawEnvelope([]byte{0x01, 0x02, 0x03})
	tx2.SetRawEnvelope([]byte{0x01, 0x02, 0x03})
	tx1.SetAuthorizationList([]*mt_proto.SetCodeAuthorization{{Address: common.HexToAddress("0x3333").Bytes(), Nonce: 1}})
	tx2.SetAuthorizationList([]*mt_proto.SetCodeAuthorization{{Address: common.HexToAddress("0x4444").Bytes(), Nonce: 2}})

	require.Equal(t, tx1.Hash(), tx2.Hash(), "precondition: Hash() is identical for shared RawEnvelope")
	assert.NotEqual(t, buildEthCallInputHash(tx1), buildEthCallInputHash(tx2), "ProtoHash must distinguish proto fields even when RawEnvelope Hash() matches")
}
