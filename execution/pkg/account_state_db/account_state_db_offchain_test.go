package account_state_db

import (
	"math/big"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meta-node-blockchain/meta-node/pkg/storage"
	p_trie "github.com/meta-node-blockchain/meta-node/pkg/trie"
)

func TestAccountStateDB_LazyLockAllocation(t *testing.T) {
	mem := &testMemoryDB{MemoryDB: storage.NewMemoryDb()}
	tr, err := p_trie.New(common.Hash{}, mem, true)
	require.NoError(t, err)

	addr := common.HexToAddress("0x1234000000000000000000000000000000000001")

	// 1. Default NewAccountStateDB: 0 locks until a mutation happens, then 65536 shards.
	onChainDB := NewAccountStateDB(tr, mem)
	require.NotNil(t, onChainDB)
	assert.Nil(t, onChainDB.accountLocks)
	_, err = onChainDB.AccountState(addr)
	require.NoError(t, err)
	assert.Nil(t, onChainDB.accountLocks, "read-only query must not allocate accountLocks")

	require.NoError(t, onChainDB.AddBalance(addr, big.NewInt(100)))
	assert.Len(t, onChainDB.accountLocks, defaultAccountLockShards)

	// 2. Off-chain NewOffChainAccountStateDB: 0 locks on read, 256 shards on mutation.
	offChainDB := NewOffChainAccountStateDB(tr, mem)
	require.NotNil(t, offChainDB)
	assert.Nil(t, offChainDB.accountLocks)
	_, err = offChainDB.AccountState(addr)
	require.NoError(t, err)
	assert.Nil(t, offChainDB.accountLocks, "off-chain read must not allocate accountLocks")

	require.NoError(t, offChainDB.AddBalance(addr, big.NewInt(50)))
	assert.Len(t, offChainDB.accountLocks, offChainAccountLockShards)
}

func TestOffChainAccountStateDB_ConcurrentMutationsAndTransfer(t *testing.T) {
	mem := &testMemoryDB{MemoryDB: storage.NewMemoryDb()}
	tr, err := p_trie.New(common.Hash{}, mem, true)
	require.NoError(t, err)

	db := NewOffChainAccountStateDB(tr, mem)
	require.NotNil(t, db)

	sender := common.HexToAddress("0x01aa000000000000000000000000000000000001")
	receiverSameShard := common.HexToAddress("0x01bb000000000000000000000000000000000002")
	receiverOtherShard := common.HexToAddress("0x02cc000000000000000000000000000000000003")

	require.NoError(t, db.AddBalance(sender, big.NewInt(100000)))
	require.Len(t, db.accountLocks, offChainAccountLockShards)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			dst := receiverOtherShard
			if idx%2 == 0 {
				dst = receiverSameShard
			}
			_ = db.ExecuteNativeTransfer(sender, dst, big.NewInt(10), big.NewInt(1), common.Hash{}, common.Hash{})
		}(i)
	}
	wg.Wait()

	as, err := db.AccountState(sender)
	require.NoError(t, err)
	assert.Equal(t, uint64(8), as.Nonce())
	assert.Equal(t, big.NewInt(100000-8*11), as.Balance())
}

