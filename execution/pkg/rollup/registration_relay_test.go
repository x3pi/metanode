package rollup

import (
	"errors"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meta-node-blockchain/meta-node/pkg/bls"
	cm "github.com/meta-node-blockchain/meta-node/pkg/common"
	"github.com/meta-node-blockchain/meta-node/pkg/parentchain"
)

// fakeRegParent is a scripted Parent Chain: registry lookups and submissions are recorded and can fail or be redirected.
type fakeRegParent struct {
	mu            sync.Mutex
	registry      map[common.Address]cm.PublicKey
	receipts      map[common.Hash]*parentchain.Receipt
	sends         []fakeSend
	sendErr       error
	lookupErr     error
	receiptErr    error
	unconfigured  bool
	lookupCount   int
	receiptCount  int
	failedReports []common.Hash
	// onSend, if set, runs inside SendRegisterAccount (e.g. to make another cluster win the race).
	onSend func(user common.Address)
	// onLookup, if set, runs inside GetAccountRegistry before checking lookupErr.
	onLookup func(user common.Address)
}

type fakeSend struct {
	user       common.Address
	clusterKey cm.PublicKey
	userSig    []byte
	clusterSig cm.Sign
}

func newFakeRegParent() *fakeRegParent {
	return &fakeRegParent{
		registry: map[common.Address]cm.PublicKey{},
		receipts: map[common.Hash]*parentchain.Receipt{},
	}
}

func (f *fakeRegParent) SendRegisterAccount(user common.Address, key cm.PublicKey, userSig []byte, clusterSig cm.Sign) (common.Hash, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sendErr != nil {
		return common.Hash{}, f.sendErr
	}
	f.sends = append(f.sends, fakeSend{user, key, append([]byte(nil), userSig...), clusterSig})
	if f.onSend != nil {
		f.onSend(user)
	}
	return common.HexToHash("0x01"), nil
}

func (f *fakeRegParent) GetReceipt(txHash common.Hash) (*parentchain.Receipt, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.receiptCount++
	if f.receiptErr != nil {
		return nil, false, f.receiptErr
	}
	if f.receipts != nil {
		if r, ok := f.receipts[txHash]; ok {
			return r, true, nil
		}
	}
	return nil, false, nil
}

func (f *fakeRegParent) GetAccountRegistry(user common.Address) (cm.PublicKey, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookupCount++
	if f.onLookup != nil {
		f.onLookup(user)
	}
	if f.lookupErr != nil {
		return cm.PublicKey{}, false, f.lookupErr
	}
	k, ok := f.registry[user]
	return k, ok, nil
}

func (f *fakeRegParent) IsConfigured() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.unconfigured
}

func (f *fakeRegParent) getLookupCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lookupCount
}

func (f *fakeRegParent) getReceiptCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.receiptCount
}

func (f *fakeRegParent) ReportTxFailure(txHash common.Hash) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failedReports = append(f.failedReports, txHash)
}

func (f *fakeRegParent) sendCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sends)
}

type relayHarness struct {
	relay     *RegistrationRelay
	parent    *fakeRegParent
	clusterKP *bls.KeyPair
	flags     sync.Map // addr -> bool: the on-chain ParentRegistered flag
}

func newRelayHarness() *relayHarness {
	h := &relayHarness{parent: newFakeRegParent(), clusterKP: bls.GenerateKeyPair()}
	h.relay = NewRegistrationRelay(h.parent, h.clusterKP.PublicKey(),
		func(digest []byte) cm.Sign { return bls.Sign(h.clusterKP.PrivateKey(), digest) },
		func(a common.Address) bool { v, ok := h.flags.Load(a); return ok && v.(bool) })
	return h
}

// userSig signs, like a real wallet/SDK, keccak256(RegistrationDigest(user)) with the user's secp256k1 key.
func (h *relayHarness) userSig(t *testing.T) (common.Address, []byte) {
	t.Helper()
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	addr := crypto.PubkeyToAddress(key.PublicKey)
	sig, err := crypto.Sign(crypto.Keccak256(h.relay.RegistrationDigest(addr)), key)
	require.NoError(t, err)
	return addr, sig
}

func TestRegistrationRelay_RejectsBadSignatures(t *testing.T) {
	h := newRelayHarness()
	addr, sig := h.userSig(t)

	// wrong length
	_, err := h.relay.Submit(addr, sig[:64])
	assert.ErrorIs(t, err, ErrInvalidRegistrationSig)
	// signature of a DIFFERENT address
	other, otherSig := h.userSig(t)
	_, err = h.relay.Submit(addr, otherSig)
	assert.ErrorIs(t, err, ErrInvalidRegistrationSig)
	_ = other
	// garbage
	_, err = h.relay.Submit(addr, make([]byte, 65))
	assert.ErrorIs(t, err, ErrInvalidRegistrationSig)
	// signature over a different cluster's message (another cluster key) must not verify here
	key, _ := crypto.GenerateKey()
	a2 := crypto.PubkeyToAddress(key.PublicKey)
	foreign := NewRegistrationRelay(h.parent, bls.GenerateKeyPair().PublicKey(), nil, nil)
	wrongCluster, _ := crypto.Sign(crypto.Keccak256(foreign.RegistrationDigest(a2)), key)
	_, err = h.relay.Submit(a2, wrongCluster)
	assert.ErrorIs(t, err, ErrInvalidRegistrationSig, "a signature for another cluster must be rejected")
	// empty address
	_, err = h.relay.Submit(common.Address{}, sig)
	assert.Error(t, err)

	h.relay.ProcessBatch()
	assert.Equal(t, 0, h.parent.sendCount(), "nothing invalid may reach the parent")
	assert.Equal(t, RegStatusNone, h.relay.Status(addr).Status)
}

func TestRegistrationRelay_AcceptsEthereumRecoveryIDForm(t *testing.T) {
	h := newRelayHarness()
	addr, sig := h.userSig(t)
	sig27 := append([]byte(nil), sig...)
	sig27[64] += 27
	res, err := h.relay.Submit(addr, sig27)
	require.NoError(t, err)
	assert.Equal(t, RegStatusPending, res.Status)
}

// The full automatic path: submit -> relay signs and sends exactly once -> parent registers this cluster -> the
// on-chain flag arrives -> CONFIRMED, with the user doing nothing besides the first request.
func TestRegistrationRelay_AutomaticPathToConfirmed(t *testing.T) {
	h := newRelayHarness()
	addr, sig := h.userSig(t)

	res, err := h.relay.Submit(addr, sig)
	require.NoError(t, err)
	assert.Equal(t, RegStatusPending, res.Status)

	h.relay.ProcessBatch()
	require.Equal(t, 1, h.parent.sendCount())
	send := h.parent.sends[0]
	assert.Equal(t, addr, send.user)
	assert.Equal(t, h.clusterKP.PublicKey(), send.clusterKey)
	assert.Equal(t, sig, send.userSig, "the user's signature is forwarded untouched")
	assert.True(t, bls.VerifySign(h.clusterKP.PublicKey(), send.clusterSig, h.relay.RegistrationDigest(addr)),
		"the cluster signature must verify against the registration digest")
	assert.Equal(t, RegStatusPending, h.relay.Status(addr).Status, "still pending until the parent answers and the flag is set")

	// parent executes it: registry now names THIS cluster
	h.parent.mu.Lock()
	h.parent.registry[addr] = h.clusterKP.PublicKey()
	h.parent.mu.Unlock()
	h.relay.ProcessBatch()
	assert.Equal(t, RegStatusPending, h.relay.Status(addr).Status, "parent chose us, but the on-chain flag is not set yet")

	// the RegistrationWorker applies the ordered event
	h.flags.Store(addr, true)
	assert.Equal(t, RegStatusConfirmed, h.relay.Status(addr).Status)
	assert.Equal(t, 1, h.parent.sendCount(), "no duplicate submission")
}

func TestRegistrationRelay_SubmitIsIdempotent(t *testing.T) {
	h := newRelayHarness()
	addr, sig := h.userSig(t)
	for i := 0; i < 5; i++ {
		res, err := h.relay.Submit(addr, sig)
		require.NoError(t, err)
		assert.Equal(t, RegStatusPending, res.Status)
	}
	h.relay.ProcessBatch()
	h.relay.ProcessBatch()
	assert.Equal(t, 1, h.parent.sendCount(), "repeated submits must produce a single parent submission")

	// an already-confirmed address is answered from the on-chain flag without touching the parent
	h.flags.Store(addr, true)
	res, err := h.relay.Submit(addr, sig)
	require.NoError(t, err)
	assert.Equal(t, RegStatusConfirmed, res.Status)
	assert.Equal(t, 1, h.parent.sendCount())
}

// The address already belongs to another cluster on the parent: no submission at all, REJECTED with the winner's key.
func TestRegistrationRelay_AlreadyRegisteredElsewhere_IsRejectedWithoutSending(t *testing.T) {
	h := newRelayHarness()
	addr, sig := h.userSig(t)
	winner := bls.GenerateKeyPair().PublicKey()
	h.parent.registry[addr] = winner

	_, err := h.relay.Submit(addr, sig)
	require.NoError(t, err)
	h.relay.ProcessBatch()

	assert.Equal(t, 0, h.parent.sendCount())
	res := h.relay.Status(addr)
	assert.Equal(t, RegStatusRejected, res.Status)
	require.NotNil(t, res.HomeCluster)
	assert.Equal(t, winner, *res.HomeCluster)

	// REJECTED is sticky: resubmitting does not re-queue anything
	res2, err := h.relay.Submit(addr, sig)
	require.NoError(t, err)
	assert.Equal(t, RegStatusRejected, res2.Status)
	h.relay.ProcessBatch()
	assert.Equal(t, 0, h.parent.sendCount())
}

// Race: both clusters submit; the other one lands first. We only learn it from the registry after our own submission.
func TestRegistrationRelay_LosesTheRaceAfterSubmitting(t *testing.T) {
	h := newRelayHarness()
	addr, sig := h.userSig(t)
	winner := bls.GenerateKeyPair().PublicKey()
	h.parent.onSend = func(user common.Address) { h.parent.registry[user] = winner } // winner executes first

	_, err := h.relay.Submit(addr, sig)
	require.NoError(t, err)
	h.relay.ProcessBatch() // sends
	require.Equal(t, 1, h.parent.sendCount())
	h.relay.ProcessBatch() // verifies

	res := h.relay.Status(addr)
	assert.Equal(t, RegStatusRejected, res.Status)
	require.NotNil(t, res.HomeCluster)
	assert.Equal(t, winner, *res.HomeCluster)
}

func TestRegistrationRelay_LockedAccountReportsDurableHomeCluster(t *testing.T) {
	h := newRelayHarness()
	addr, _ := h.userSig(t)
	winner := bls.GenerateKeyPair().PublicKey()
	var locked atomic.Bool

	h.relay.SetLockedChecker(func(common.Address) bool { return locked.Load() })
	h.relay.SetLockedHomeClusterChecker(func(common.Address) cm.PublicKey { return winner })
	locked.Store(true)

	// This simulates a restart: there is no in-memory relay entry, so the
	// response must come exclusively from durable account state.
	res := h.relay.Status(addr)
	assert.Equal(t, RegStatusRejected, res.Status)
	require.NotNil(t, res.HomeCluster)
	assert.Equal(t, winner, *res.HomeCluster)
}

func TestRegistrationRelay_ParentFailureRetriesThenFailsThenAllowsResubmit(t *testing.T) {
	h := newRelayHarness()
	h.relay.maxAttempts = 3
	addr, sig := h.userSig(t)
	h.parent.sendErr = errors.New("parent unreachable")

	_, err := h.relay.Submit(addr, sig)
	require.NoError(t, err)
	for i := 0; i < 2; i++ {
		h.relay.ProcessBatch()
		assert.Equal(t, RegStatusPending, h.relay.Status(addr).Status, "still retrying after attempt %d", i+1)
	}
	h.relay.ProcessBatch() // third failure exhausts the attempts
	res := h.relay.Status(addr)
	assert.Equal(t, RegStatusFailed, res.Status)
	assert.Contains(t, res.Reason, "parent unreachable")
	assert.Equal(t, 0, h.parent.sendCount())

	// parent recovers; the user resubmits and it goes through
	h.parent.mu.Lock()
	h.parent.sendErr = nil
	h.parent.mu.Unlock()
	res, err = h.relay.Submit(addr, sig)
	require.NoError(t, err)
	assert.Equal(t, RegStatusPending, res.Status)
	h.relay.ProcessBatch()
	assert.Equal(t, 1, h.parent.sendCount())
}

func TestRegistrationRelay_RegistryLookupErrorIsRetried(t *testing.T) {
	h := newRelayHarness()
	addr, sig := h.userSig(t)
	h.parent.lookupErr = errors.New("registry unavailable")
	_, err := h.relay.Submit(addr, sig)
	require.NoError(t, err)
	h.relay.ProcessBatch()
	assert.Equal(t, RegStatusPending, h.relay.Status(addr).Status)
	assert.Equal(t, 0, h.parent.sendCount(), "never submit blind while the registry cannot be consulted")

	h.parent.mu.Lock()
	h.parent.lookupErr = nil
	h.parent.mu.Unlock()
	h.relay.ProcessBatch()
	assert.Equal(t, 1, h.parent.sendCount())
}

func TestRegistrationRelay_BoundsAreEnforced(t *testing.T) {
	// tracked-request table
	h := newRelayHarness()
	h.relay.maxTracked = 3
	for i := 0; i < 3; i++ {
		a, s := h.userSig(t)
		_, err := h.relay.Submit(a, s)
		require.NoError(t, err)
	}
	a, s := h.userSig(t)
	_, err := h.relay.Submit(a, s)
	assert.ErrorIs(t, err, ErrRegistrationBusy)
	assert.Equal(t, RegStatusNone, h.relay.Status(a).Status, "a rejected-as-busy request leaves no state behind")

	// queue length
	h2 := newRelayHarness()
	h2.relay.queue = make(chan common.Address, 2)
	for i := 0; i < 2; i++ {
		a, s := h2.userSig(t)
		_, err := h2.relay.Submit(a, s)
		require.NoError(t, err)
	}
	a2, s2 := h2.userSig(t)
	_, err = h2.relay.Submit(a2, s2)
	assert.ErrorIs(t, err, ErrRegistrationBusy)
	assert.Equal(t, RegStatusNone, h2.relay.Status(a2).Status)
}

// A relay restart loses only the in-memory queue: the on-chain flag still answers, and the user can resubmit.
func TestRegistrationRelay_RestartKeepsConfirmedAndAllowsResubmit(t *testing.T) {
	h := newRelayHarness()
	addr, sig := h.userSig(t)
	h.flags.Store(addr, true)
	assert.Equal(t, RegStatusConfirmed, h.relay.Status(addr).Status)

	pending, psig := h.userSig(t)
	fresh := NewRegistrationRelay(h.parent, h.clusterKP.PublicKey(),
		func(d []byte) cm.Sign { return bls.Sign(h.clusterKP.PrivateKey(), d) },
		func(a common.Address) bool { v, ok := h.flags.Load(a); return ok && v.(bool) })
	assert.Equal(t, RegStatusConfirmed, fresh.Status(addr).Status)
	assert.Equal(t, RegStatusNone, fresh.Status(pending).Status, "unconfirmed requests are not durable across a restart")
	res, err := fresh.Submit(pending, psig)
	require.NoError(t, err)
	assert.Equal(t, RegStatusPending, res.Status)
	_ = sig
}

func TestRegistrationRelay_StopIsIdempotentAndLoopProcesses(t *testing.T) {
	h := newRelayHarness()
	h.relay.interval = 5 * 1000 * 1000 // 5ms
	h.relay.Start()
	addr, sig := h.userSig(t)
	_, err := h.relay.Submit(addr, sig)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return h.parent.sendCount() == 1 }, 3*1000*1000*1000, 5*1000*1000)
	h.relay.Stop()
	h.relay.Stop() // must not panic
}

func TestRegistrationRelay_ConcurrentSubmitsAreSafe(t *testing.T) {
	h := newRelayHarness()
	h.relay.maxTracked = 10_000
	h.relay.queue = make(chan common.Address, 10_000)
	var wg sync.WaitGroup
	var ok atomic.Int64
	addr, sig := h.userSig(t)
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := h.relay.Submit(addr, sig); err == nil { // same address from many goroutines
				ok.Add(1)
			}
			_ = h.relay.Status(addr)
		}()
	}
	wg.Wait()
	assert.Equal(t, int64(64), ok.Load())
	h.relay.ProcessBatch()
	assert.Equal(t, 1, h.parent.sendCount(), "64 concurrent submits for one address must send exactly once")
}

func TestRegistrationRelay_DurableQueueSurvivesRestartAndReplays(t *testing.T) {
	parent := newFakeRegParent()
	kp := bls.GenerateKeyPair()
	var flags sync.Map

	registeredFn := func(a common.Address) bool {
		v, ok := flags.Load(a)
		return ok && v.(bool)
	}

	kv := NewMemoryKVStore()
	store := NewKVRelayStore(kv)

	// Instance 1: submits request while relay is not processing batches yet
	relay1 := NewRegistrationRelay(parent, kp.PublicKey(),
		func(digest []byte) cm.Sign { return bls.Sign(kp.PrivateKey(), digest) },
		registeredFn)
	require.NoError(t, relay1.SetStore(store))

	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	addr := crypto.PubkeyToAddress(key.PublicKey)
	sig, err := crypto.Sign(crypto.Keccak256(relay1.RegistrationDigest(addr)), key)
	require.NoError(t, err)

	res1, err := relay1.Submit(addr, sig)
	require.NoError(t, err)
	assert.Equal(t, RegStatusPending, res1.Status)

	// Simulate "kill -9" / crash: relay1 is dropped without processing
	relay1 = nil

	// Instance 2: restarts using the same durable store
	relay2 := NewRegistrationRelay(parent, kp.PublicKey(),
		func(digest []byte) cm.Sign { return bls.Sign(kp.PrivateKey(), digest) },
		registeredFn)
	require.NoError(t, relay2.SetStore(store))

	// Status before processing must be PENDING (recovered from durable store)
	res2 := relay2.Status(addr)
	assert.Equal(t, RegStatusPending, res2.Status)

	// Now relay2 processes the re-queued batch: relays to parent
	relay2.ProcessBatch()
	assert.Equal(t, 1, parent.sendCount(), "relay2 must submit reloaded request to parent")

	// Parent registers the account to this cluster
	parent.mu.Lock()
	parent.registry[addr] = kp.PublicKey()
	parent.mu.Unlock()

	// Verify phase: parent confirms
	relay2.ProcessBatch()

	// On-chain flag is set (e.g. by RegistrationWorker)
	flags.Store(addr, true)

	// Final status is CONFIRMED
	assert.Equal(t, RegStatusConfirmed, relay2.Status(addr).Status)

	// Idempotent: submitting again returns CONFIRMED
	res3, err := relay2.Submit(addr, sig)
	require.NoError(t, err)
	assert.Equal(t, RegStatusConfirmed, res3.Status)
}

func TestRegistrationRelay_ReloadDropsRegisteredAndBoundsMemory(t *testing.T) {
	kv := NewMemoryKVStore()
	store := NewKVRelayStore(kv)
	registered := map[common.Address]bool{}
	for i := 0; i < 6; i++ {
		u := common.BigToAddress(big.NewInt(int64(i + 1)))
		require.NoError(t, store.Put(&RelayRecord{User: u, UserSig: []byte{1}, Status: RegStatusPending}))
		if i < 2 {
			registered[u] = true
		}
	}
	r := NewRegistrationRelay(nil, cm.PublicKey{}, func([]byte) cm.Sign { return cm.Sign{} }, func(a common.Address) bool { return registered[a] })
	r.maxTracked = 3
	require.NoError(t, r.SetStore(store))
	require.Len(t, r.entries, 3, "memory stays bounded")
	left, _ := store.ScanAll()
	require.Len(t, left, 4, "records of already-registered users are deleted from the store")
	for _, rec := range left {
		require.False(t, registered[rec.User])
	}
	// a record that did not fit in memory is still answered (lazy load)
	for _, rec := range left {
		require.Equal(t, RegStatusPending, r.Status(rec.User).Status)
	}
}

func TestRegistrationRelay_PendingStats(t *testing.T) {
	h := newRelayHarness()

	// Initial empty stats
	cnt, maxAge := h.relay.PendingStats()
	require.Equal(t, 0, cnt)
	require.Equal(t, float64(0), maxAge)

	addr, sig := h.userSig(t)
	res, err := h.relay.Submit(addr, sig)
	require.NoError(t, err)
	require.Equal(t, RegStatusPending, res.Status)

	time.Sleep(10 * time.Millisecond)
	cnt, maxAge = h.relay.PendingStats()
	require.Equal(t, 1, cnt)
	require.Greater(t, maxAge, float64(0.005))
}

func TestRegistrationRelay_LockProposalFailureRetriesAndDoesNotMarkRejected(t *testing.T) {
	h := newRelayHarness()
	addr, sig := h.userSig(t)
	winner := bls.GenerateKeyPair().PublicKey()
	h.parent.registry[addr] = winner // parent confirmed another cluster

	var lockAttempts int
	h.relay.SetLockProposer(func(user common.Address, home cm.PublicKey) error {
		lockAttempts++
		if lockAttempts == 1 {
			return errors.New("temporary txpool full")
		}
		return nil
	})

	_, err := h.relay.Submit(addr, sig)
	require.NoError(t, err)

	// First verify: lockProposer returns error, must NOT be marked Rejected immediately
	h.relay.ProcessBatch()
	assert.Equal(t, 1, lockAttempts)
	assert.Equal(t, RegStatusPending, h.relay.Status(addr).Status, "status must remain pending/retrying")

	// Second verify: lockProposer succeeds, now marked Rejected
	h.relay.ProcessBatch()
	assert.Equal(t, 2, lockAttempts)
	res := h.relay.Status(addr)
	assert.Equal(t, RegStatusRejected, res.Status)
	require.NotNil(t, res.HomeCluster)
	assert.Equal(t, winner, *res.HomeCluster)
}

// Exercise asynchronous proposal acceptance separately from committee execution.
func TestRegistrationRelay_WaitsForCommitteeLockExecution(t *testing.T) {
	h := newRelayHarness()
	user, sig := h.userSig(t)
	winner := bls.GenerateKeyPair().PublicKey()
	h.parent.registry[user] = winner
	db := newCoattestMockStateDB()
	handler := NewAccountRegistryHandler(h.clusterKP.PublicKey())
	handler.SetChainID(991)
	vals := []*bls.KeyPair{bls.GenerateKeyPair(), bls.GenerateKeyPair(), bls.GenerateKeyPair(), bls.GenerateKeyPair()}
	committee := &mockCommitteeProvider{}
	for _, v := range vals {
		committee.validators = append(committee.validators, v.PublicKey())
	}
	store := NewDBAttestationStore(newMemSCDB())
	h.relay.SetLockedChecker(db.GetLocked)
	h.relay.SetProvisionalChecker(db.GetProvisional)
	makePayload := func(v *bls.KeyPair) []byte {
		digest := ComputeAccountLockedAttestDigest(991, user, winner, 0)
		p := AccountRegistrationPayload{Kind: SystemPayloadKindAccountLocked, User: user, HomeCluster: winner,
			Attestations: []RegistrationAttestation{{ValidatorPubkey: v.PublicKey(), Signature: bls.Sign(v.PrivateKey(), digest)}}}
		data, err := p.MarshalProto()
		require.NoError(t, err)
		return data
	}
	attempts := 0
	var queued []byte
	h.relay.SetLockProposer(func(u common.Address, home cm.PublicKey) error {
		require.Equal(t, user, u)
		require.Equal(t, winner, home)
		attempts++
		queued = makePayload(vals[0])
		return nil // Accepted by pool; execution has not happened yet.
	})
	_, err := h.relay.Submit(user, sig)
	require.NoError(t, err)
	db.SetProvisional(user, true)
	h.relay.ProcessBatch()
	require.Positive(t, attempts)
	entry, ok := h.relay.snapshot(user)
	require.True(t, ok)
	require.NotEqual(t, RegStatusRejected, entry.status)
	require.True(t, entry.submitted)
	// An execution rejection must not stop reconciliation.
	require.Error(t, handler.ApplyAttested(db, store, &mockCommitteeProvider{}, queued))
	before := attempts
	h.relay.ProcessBatch()
	require.Greater(t, attempts, before)
	// A valid validator key distinct from the cluster key is accepted, but one share is insufficient.
	require.NoError(t, handler.ApplyAttested(db, store, committee, queued))
	require.False(t, db.GetLocked(user))
	h.relay.ProcessBatch()
	entry, _ = h.relay.snapshot(user)
	require.NotEqual(t, RegStatusRejected, entry.status)
	require.NoError(t, handler.ApplyAttested(db, store, committee, makePayload(vals[1])))
	require.True(t, db.GetLocked(user))
	before = attempts
	h.relay.ProcessBatch()
	require.Equal(t, before, attempts, "do not propose again after lock is committed")
	entry, _ = h.relay.snapshot(user)
	require.Equal(t, RegStatusRejected, entry.status)
	require.NotNil(t, entry.home)
	require.Equal(t, winner, *entry.home)
}

func TestReview3_BugA_DuplicateProvisionalProposalsEveryTick(t *testing.T) {
	h := newRelayHarness()
	user, sig := h.userSig(t)
	h.parent.lookupErr = errors.New("parent chain offline")

	provisionalCalls := 0
	h.relay.SetProvisionalProposer(func(u common.Address, us []byte) error {
		require.Equal(t, user, u)
		provisionalCalls++
		return nil
	})
	isProv := true
	h.relay.SetProvisionalChecker(func(a common.Address) bool {
		return a == user && isProv
	})

	_, err := h.relay.Submit(user, sig)
	require.NoError(t, err)

	for i := 0; i < 10; i++ {
		h.relay.ProcessBatch()
	}

	assert.Equal(t, 0, provisionalCalls, "provisionalProposer must not be called when account is already provisional on-chain")
}

func TestReview3_BugB_ProvisionalSubmittedNeverResubmitsAfterMaxVerifies(t *testing.T) {
	h := newRelayHarness()
	h.relay.maxVerifies = 5
	user, sig := h.userSig(t)

	isProv := false
	h.relay.SetProvisionalChecker(func(a common.Address) bool {
		return a == user && isProv
	})

	_, err := h.relay.Submit(user, sig)
	require.NoError(t, err)

	// Tick 1: ProcessBatch sends SendRegisterAccount (submitted=true)
	h.relay.ProcessBatch()
	assert.Equal(t, 1, h.parent.sendCount())

	// Account becomes provisional on-chain
	isProv = true

	entry, ok := h.relay.snapshot(user)
	require.True(t, ok)
	assert.True(t, entry.submitted)

	// Now simulate parent dropped tx from mempool (so found=false, err=nil).
	// Run past maxVerifies (e.g. 10 ticks).
	for i := 0; i < 10; i++ {
		h.relay.ProcessBatch()
	}

	// Because of R2 fix, it should have reset submitted=false and resubmitted SendRegisterAccount!
	assert.Greater(t, h.parent.sendCount(), 1, "SendRegisterAccount must be retried after maxVerifies when tx dropped on parent")
}

func TestReview3_S3_LocalConfigErrorsAndThreshold(t *testing.T) {
	// Subtest 1: ErrNoNodesConfigured does not trigger provisional proposal
	t.Run("NoNodesConfigured", func(t *testing.T) {
		h := newRelayHarness()
		user, sig := h.userSig(t)
		h.parent.unconfigured = true
		h.parent.lookupErr = parentchain.ErrNoNodesConfigured
		calls := 0
		h.relay.SetProvisionalProposer(func(u common.Address, us []byte) error {
			calls++
			return nil
		})
		_, err := h.relay.Submit(user, sig)
		require.NoError(t, err)
		for i := 0; i < 5; i++ {
			h.relay.ProcessBatch()
		}
		assert.Equal(t, 0, calls, "ErrNoNodesConfigured must never trigger provisionalProposer")
	})

	// Subtest 2: Missing private key error does not trigger provisional proposal
	t.Run("PrivateKeyNotConfigured", func(t *testing.T) {
		h := newRelayHarness()
		user, sig := h.userSig(t)
		h.parent.unconfigured = true
		h.parent.sendErr = errors.New("cannot SendRegisterAccount: private key not configured")
		calls := 0
		h.relay.SetProvisionalProposer(func(u common.Address, us []byte) error {
			calls++
			return nil
		})
		_, err := h.relay.Submit(user, sig)
		require.NoError(t, err)
		for i := 0; i < 5; i++ {
			h.relay.ProcessBatch()
		}
		assert.Equal(t, 0, calls, "private key not configured must never trigger provisionalProposer")
	})

	// Subtest 3: a network outage proposes provisional activation on Submit (no waiting for more failures)
	t.Run("ProposesOnFirstFailure", func(t *testing.T) {
		h := newRelayHarness()
		user, sig := h.userSig(t)
		h.parent.lookupErr = errors.New("network timeout")
		calls := 0
		h.relay.SetProvisionalProposer(func(u common.Address, us []byte) error {
			calls++
			return nil
		})
		_, err := h.relay.Submit(user, sig)
		require.NoError(t, err)
		assert.Equal(t, 1, calls, "Must propose provisional immediately at Submit")

		h.relay.ProcessBatch()
		assert.Equal(t, 1, calls, "Cooldown must avoid re-proposing on the immediate next tick")
	})
}

func TestRegistrationRelay_ProposesProvisionalImmediatelyWhenParentIsUp(t *testing.T) {
	h := newRelayHarness()
	user, sig := h.userSig(t)
	calls := 0
	h.relay.SetProvisionalProposer(func(u common.Address, us []byte) error {
		require.Equal(t, user, u)
		calls++
		return nil
	})
	_, err := h.relay.Submit(user, sig)
	require.NoError(t, err)
	assert.Equal(t, 1, calls, "provisional activation must be proposed right at Submit")

	h.relay.ProcessBatch()
	assert.Equal(t, 1, calls, "provisional activation must not duplicate on the first tick")
	assert.Equal(t, 1, h.parent.sendCount(), "registration must still be relayed to the parent")
}

func TestRegistrationRelay_SyncAlertIsSentOncePerEpisode(t *testing.T) {
	h := newRelayHarness()
	user, sig := h.userSig(t)
	h.parent.lookupErr = errors.New("parent chain offline")
	_, err := h.relay.Submit(user, sig)
	require.NoError(t, err)

	h.relay.ProcessBatch()
	entry, _ := h.relay.snapshot(user)
	require.True(t, entry.alerted, "first sync failure must raise an alert")

	h.relay.markConfirmed(user)
	_, tracked := h.relay.snapshot(user)
	assert.False(t, tracked, "a confirmed request is dropped from memory (re-arming its alert)")
}

func TestRegistrationRelay_FullQueue_VerifyOneRetriesWhenQueueDrains(t *testing.T) {
	h := newRelayHarness()
	h.relay.maxVerifies = 2
	user, sig := h.userSig(t)

	isProv := false
	h.relay.SetProvisionalChecker(func(a common.Address) bool {
		return a == user && isProv
	})

	_, err := h.relay.Submit(user, sig)
	require.NoError(t, err)

	// Step 1: Send tx, submitted=true
	h.relay.ProcessBatch()
	assert.Equal(t, 1, h.parent.sendCount())

	isProv = true
	entry, ok := h.relay.snapshot(user)
	require.True(t, ok)
	assert.True(t, entry.submitted)

	// Fill r.queue to its capacity
	for {
		select {
		case h.relay.queue <- common.HexToAddress("0xdead"):
		default:
			goto QueueFull
		}
	}
QueueFull:

	// Step 2: verifyOne reaches maxVerifies (2 times)
	// verifyOne call 1 (verifies becomes 1)
	h.relay.verifyOne(user)
	entry, _ = h.relay.snapshot(user)
	assert.True(t, entry.submitted)

	// verifyOne call 2 (verifies reaches maxVerifies 2):
	// Queue is full! It should NOT be dropped; instead submitted remains true and verifies = maxVerifies
	h.relay.verifyOne(user)
	entry, _ = h.relay.snapshot(user)
	assert.True(t, entry.submitted, "Request must remain submitted=true when queue is full")
	assert.Equal(t, h.relay.maxVerifies, entry.verifies)
	assert.Equal(t, "retry queue full; waiting to resubmit", entry.reason)

	// Step 3: Drain the queue
	drained := 0
	for len(h.relay.queue) > 0 {
		<-h.relay.queue
		drained++
	}
	require.Positive(t, drained)

	// Step 4: Now queue has room! verifyOne should successfully enqueue
	h.relay.verifyOne(user)
	entry, _ = h.relay.snapshot(user)
	assert.False(t, entry.submitted, "submitted must become false once enqueued")
	assert.Equal(t, 0, entry.verifies)

	// Step 5: ProcessBatch should pop from queue and resubmit SendRegisterAccount!
	h.relay.ProcessBatch()
	assert.Equal(t, 2, h.parent.sendCount(), "SendRegisterAccount must be retried after queue drains")
}

func TestRegistrationRelay_FullQueue_ParentConfirmsWhileWaiting(t *testing.T) {
	h := newRelayHarness()
	h.relay.maxVerifies = 2
	user, sig := h.userSig(t)

	isProv := false
	h.relay.SetProvisionalChecker(func(a common.Address) bool {
		return a == user && isProv
	})

	_, err := h.relay.Submit(user, sig)
	require.NoError(t, err)

	h.relay.ProcessBatch()
	assert.Equal(t, 1, h.parent.sendCount())

	isProv = true

	// Put into full-queue waiting state
	h.relay.update(user, func(e *relayEntry) {
		e.status = RegStatusProvisional
		e.submitted = true
		e.verifies = h.relay.maxVerifies
		e.reason = "retry queue full; waiting to resubmit"
	})

	// Parent confirms while waiting
	h.parent.mu.Lock()
	h.parent.registry[user] = h.clusterKP.PublicKey()
	h.parent.mu.Unlock()
	h.flags.Store(user, true) // on-chain registered

	// Next verifyOne should confirm the account
	h.relay.verifyOne(user)
	res := h.relay.Status(user)
	assert.Equal(t, RegStatusConfirmed, res.Status, "Account must be confirmed when parent confirms during full queue wait")
}

func TestRegistrationRelay_FullQueue_RetryOrFailKeepsProvisionalAlive(t *testing.T) {
	h := newRelayHarness()
	user, sig := h.userSig(t)

	isProv := false
	h.relay.SetProvisionalChecker(func(a common.Address) bool {
		return a == user && isProv
	})

	_, err := h.relay.Submit(user, sig)
	require.NoError(t, err)

	isProv = true

	// The relay loop has taken the request off the queue (as ProcessBatch does before relayOne).
	<-h.relay.queue
	h.relay.update(user, func(e *relayEntry) { e.queued = false })

	// Fill queue to capacity
	for {
		select {
		case h.relay.queue <- common.HexToAddress("0xdead"):
		default:
			goto QueueFilled
		}
	}
QueueFilled:

	// retryOrFail is called when parent fails
	h.relay.retryOrFail(user, "parent offline")

	entry, ok := h.relay.snapshot(user)
	require.True(t, ok)
	assert.Equal(t, RegStatusPending, entry.status, "Provisional request must NOT be marked FAILED on full queue")
	assert.True(t, entry.submitted, "Provisional request must be marked submitted=true to be polled by verifyOne")
	assert.Equal(t, h.relay.maxVerifies, entry.verifies)
}

func TestReview5_RetryOrFail_NonProvisionalFailsEvenWithProposerConfigured(t *testing.T) {
	h := newRelayHarness()
	h.relay.maxAttempts = 3
	user, sig := h.userSig(t)

	// Even if provisionalProposer is configured (standard in production),
	// an account that is not provisional must still transition to FAILED when attempts exhaust.
	h.relay.SetProvisionalProposer(func(u common.Address, us []byte) error {
		return nil
	})
	h.relay.SetProvisionalChecker(func(a common.Address) bool {
		return false
	})

	_, err := h.relay.Submit(user, sig)
	require.NoError(t, err)

	for i := 0; i < h.relay.maxAttempts; i++ {
		h.relay.retryOrFail(user, "persistent error")
	}

	entry, ok := h.relay.snapshot(user)
	require.True(t, ok)
	assert.Equal(t, RegStatusFailed, entry.status, "Non-provisional request must reach FAILED once maxAttempts exhausted")
}

func TestRegistrationRelay_ParentRejectionNonceMismatch_FailsOrRetriesWithReason(t *testing.T) {
	h := newRelayHarness()
	user, sig := h.userSig(t)

	// User submits registration
	res, err := h.relay.Submit(user, sig)
	require.NoError(t, err)
	assert.Equal(t, RegStatusPending, res.Status)

	// relayOne runs and sends transaction to parent
	h.relay.relayOne(user)
	entry, ok := h.relay.snapshot(user)
	require.True(t, ok)
	assert.True(t, entry.submitted)
	txHash := entry.txHash
	assert.NotEqual(t, common.Hash{}, txHash)

	// Parent node executed block and rejected transaction with errCode 103 (nonce mismatch)
	h.parent.mu.Lock()
	h.parent.receipts[txHash] = &parentchain.Receipt{
		TxHash:    txHash,
		Status:    0,
		ErrorCode: 103,
	}
	h.parent.mu.Unlock()

	// verifyOne polls
	notifiedCh := make(chan RegistrationResult, 1)
	h.relay.SetOnStatusChanged(func(u common.Address, r RegistrationResult) {
		if u == user {
			select {
			case notifiedCh <- r:
			default:
			}
		}
	})

	h.relay.verifyOne(user)

	var notifiedResult RegistrationResult
	select {
	case notifiedResult = <-notifiedCh:
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for onStatusChanged callback")
	}

	// Immediately verifies that reason is set to sender nonce mismatch and status changed
	entryAfter, ok := h.relay.snapshot(user)
	require.True(t, ok)
	assert.False(t, entryAfter.submitted, "After parent rejection, submitted must be reset to false so it can re-relay")
	assert.Contains(t, entryAfter.reason, "nonce mismatch (errCode=103)")
	assert.Contains(t, notifiedResult.Reason, "nonce mismatch (errCode=103)")

	// Status query via Status() returns meaningful reason immediately
	st := h.relay.Status(user)
	assert.Equal(t, RegStatusPending, st.Status)
	assert.Contains(t, st.Reason, "nonce mismatch (errCode=103)")

	// ReportTxFailure was called on parent to reset nonce pipeline
	h.parent.mu.Lock()
	assert.Contains(t, h.parent.failedReports, txHash)
	h.parent.mu.Unlock()
}

func TestRegistrationRelay_GeneralParentRejection_ReportsFailureAndRetries(t *testing.T) {
	h := newRelayHarness()
	user, sig := h.userSig(t)

	// User submits registration
	_, err := h.relay.Submit(user, sig)
	require.NoError(t, err)

	// relayOne runs and sends transaction to parent
	h.relay.relayOne(user)
	entry, ok := h.relay.snapshot(user)
	require.True(t, ok)
	txHash := entry.txHash
	assert.NotEqual(t, common.Hash{}, txHash)

	// Parent node executed block and rejected transaction with general error (e.g. errCode 101: invalid sig)
	h.parent.mu.Lock()
	h.parent.receipts[txHash] = &parentchain.Receipt{
		TxHash:    txHash,
		Status:    0,
		ErrorCode: 101,
	}
	h.parent.mu.Unlock()

	notifiedCh := make(chan RegistrationResult, 1)
	h.relay.SetOnStatusChanged(func(u common.Address, r RegistrationResult) {
		if u == user {
			select {
			case notifiedCh <- r:
			default:
			}
		}
	})

	h.relay.verifyOne(user)

	var notifiedResult RegistrationResult
	select {
	case notifiedResult = <-notifiedCh:
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for onStatusChanged callback")
	}

	assert.Contains(t, notifiedResult.Reason, "errCode=101")
	h.parent.mu.Lock()
	assert.Contains(t, h.parent.failedReports, txHash, "ReportTxFailure must be called for ALL rejected transactions, not just errCode=103")
	h.parent.mu.Unlock()
}

func TestRegistrationRelay_FollowerDoesNotSendToParent_WatchOnlyStillRuns(t *testing.T) {
	h := newRelayHarness()
	var isLeader atomic.Bool
	isLeader.Store(false)
	h.relay.SetLeaderChecker(isLeader.Load)

	// 1. Owned request queued on a follower must stay queued and never submit to Parent Chain while !isLeader.
	user, sig := h.userSig(t)
	res, err := h.relay.Submit(user, sig)
	require.NoError(t, err)
	assert.Equal(t, RegStatusPending, res.Status)

	// 2. Provisional watch-only reconciliation must STILL run on followers so cross-cluster locks reach quorum.
	watchedUser := common.HexToAddress("0xdeadbeef00000000000000000000000000000001")
	otherCluster := bls.GenerateKeyPair().PublicKey()
	h.parent.mu.Lock()
	h.parent.registry[watchedUser] = otherCluster
	h.parent.mu.Unlock()

	var lockMu sync.Mutex
	var lockedUsers []common.Address
	h.relay.SetLockProposer(func(u common.Address, home cm.PublicKey) error {
		lockMu.Lock()
		lockedUsers = append(lockedUsers, u)
		lockMu.Unlock()
		return nil
	})
	h.relay.EnqueueWatch(watchedUser, common.HexToHash("0xabc1"))

	h.relay.ProcessBatch()

	h.parent.mu.Lock()
	assert.Empty(t, h.parent.sends, "follower must not send registration txs to Parent Chain")
	h.parent.mu.Unlock()

	lockMu.Lock()
	assert.Contains(t, lockedUsers, watchedUser, "watchOnly lock reconciliation must still run on followers")
	lockMu.Unlock()

	// 3. Once promoted to leader, the next ProcessBatch drains the held queue and submits to Parent Chain.
	isLeader.Store(true)
	h.relay.ProcessBatch()

	h.parent.mu.Lock()
	require.Len(t, h.parent.sends, 1, "promoted leader must send the queued registration")
	assert.Equal(t, user, h.parent.sends[0].user)
	h.parent.mu.Unlock()
}

// TestRegistrationRelay_FollowerLoadsWatchOnlyFromStore verifies that a follower (canSend=false) still
// loads watchOnly entries from the durable store into memory via loadStoreIfNeeded. This is required so
// every validator can co-sign account locks (quorum f+1 requirement), regardless of leader status.
func TestRegistrationRelay_FollowerLoadsWatchOnlyFromStore(t *testing.T) {
	kv := NewMemoryKVStore()
	store := NewKVRelayStore(kv)
	watchedUser := common.HexToAddress("0xdeadbeef00000000000000000000000000000002")

	// Pre-populate the store with a watchOnly entry that won't fit in memory on startup.
	rec := &RelayRecord{User: watchedUser, WatchOnly: true, Status: RegStatusProvisional}
	require.NoError(t, store.Put(rec))

	h := newRelayHarness()
	// Restrict memory so the entry stays only in the store initially.
	h.relay.maxWatched = 0
	require.NoError(t, h.relay.SetStore(store))

	var isLeader atomic.Bool
	isLeader.Store(false)
	h.relay.SetLeaderChecker(isLeader.Load)

	// Increase maxWatched so there is room now, then run a tick.
	h.relay.maxWatched = 10
	h.relay.ProcessBatch()

	// The watchOnly entry should now be in memory even though the node is a follower.
	h.relay.mu.Lock()
	_, ok := h.relay.entries[watchedUser]
	h.relay.mu.Unlock()
	assert.True(t, ok, "follower must load watchOnly entry from store into memory (needed for co-signing)")

	// And still nothing was sent to Parent Chain.
	h.parent.mu.Lock()
	assert.Empty(t, h.parent.sends, "follower must not submit registrations to Parent Chain")
	h.parent.mu.Unlock()
}

// TestRegistrationRelay_SubmitProvisionalNoOwnedEntryCreatesEntry verifies that when a node becomes
// leader and the account is already provisional on-chain but the previous leader's owned entry was not
// replicated, Submit() creates a new owned entry and enqueues it rather than returning PROVISIONAL and
// leaving the account stuck.
func TestRegistrationRelay_SubmitProvisionalNoOwnedEntryCreatesEntry(t *testing.T) {
	h := newRelayHarness()
	user, sig := h.userSig(t)

	// Mark the account as provisional on-chain (simulates: previous leader sent provisional tx).
	var provMu sync.Mutex
	provisionalAccounts := map[common.Address]bool{}
	h.relay.SetProvisionalChecker(func(a common.Address) bool {
		provMu.Lock()
		defer provMu.Unlock()
		return provisionalAccounts[a]
	})
	provMu.Lock()
	provisionalAccounts[user] = true
	provMu.Unlock()

	// No owned entry in memory (leader changed, previous entry lost).
	h.relay.mu.Lock()
	_, exists := h.relay.entries[user]
	h.relay.mu.Unlock()
	require.False(t, exists, "precondition: no owned entry exists")

	// Submit on the new leader.
	res, err := h.relay.Submit(user, sig)
	require.NoError(t, err)

	// Should not short-circuit to PROVISIONAL without creating an owned entry.
	h.relay.mu.Lock()
	e, exists := h.relay.entries[user]
	ownedCreated := exists && !e.watchOnly
	h.relay.mu.Unlock()

	assert.True(t, ownedCreated, "Submit must create an owned entry when account is provisional but no owned entry exists")
	// Status can be PROVISIONAL or PENDING — both mean the new leader is tracking it.
	assert.True(t, res.Status == RegStatusProvisional || res.Status == RegStatusPending,
		"expected PROVISIONAL or PENDING, got %s", res.Status)
}

// TestRegistrationRelay_SubmitAdoptsWatchOnlyProvisional covers the leader-change case: every validator holds a
// watch-only entry once account_provisional executes, so a re-submit on the new leader must turn that entry into an
// owned request and send it to the Parent Chain instead of answering PROVISIONAL forever.
func TestRegistrationRelay_SubmitAdoptsWatchOnlyProvisional(t *testing.T) {
	h := newRelayHarness()
	h.relay.SetStore(NewKVRelayStore(NewMemoryKVStore()))
	user, sig := h.userSig(t)
	h.relay.SetProvisionalChecker(func(a common.Address) bool { return a == user })
	h.relay.Watch(user, common.Hash{1})

	res, err := h.relay.Submit(user, sig)
	require.NoError(t, err)
	assert.Equal(t, RegStatusProvisional, res.Status)

	h.relay.mu.Lock()
	e := h.relay.entries[user]
	require.NotNil(t, e)
	assert.False(t, e.watchOnly, "watch-only entry must be adopted as an owned request")
	assert.Equal(t, sig, e.userSig)
	h.relay.mu.Unlock()

	for i := 0; i < 5 && h.parent.sendCount() == 0; i++ {
		h.relay.ProcessBatch()
	}
	require.Equal(t, 1, h.parent.sendCount(), "the new leader must send the adopted request to the Parent Chain")
	h.parent.mu.Lock()
	assert.Equal(t, user, h.parent.sends[0].user)
	h.parent.mu.Unlock()

	// A second submit while the owned request is in flight is idempotent.
	_, err = h.relay.Submit(user, sig)
	require.NoError(t, err)
	h.relay.ProcessBatch()
	assert.Equal(t, 1, h.parent.sendCount())
}

// TestRegistrationRelay_FollowerHandsOffUnsentRequests: a node that accepted requests as leader but lost leadership
// before sending them re-submits them to the new leader without any user action, then keeps only a watch-only copy
// (provisional accounts, needed for lock co-signing) or nothing (not yet provisional).
func TestRegistrationRelay_FollowerHandsOffUnsentRequests(t *testing.T) {
	h := newRelayHarness()
	store := NewKVRelayStore(NewMemoryKVStore())
	require.NoError(t, h.relay.SetStore(store))
	provUser, provSig := h.userSig(t)
	pendUser, pendSig := h.userSig(t)
	var prov sync.Map
	h.relay.SetProvisionalChecker(func(a common.Address) bool { _, ok := prov.Load(a); return ok })

	var isLeader atomic.Bool
	isLeader.Store(true)
	h.relay.SetLeaderChecker(isLeader.Load)
	var fwdMu sync.Mutex
	forwarded := map[common.Address][]byte{}
	var fwdErr atomic.Bool
	h.relay.SetLeaderForwarder(func(u common.Address, s []byte) error {
		if fwdErr.Load() {
			return errors.New("no leader")
		}
		fwdMu.Lock()
		forwarded[u] = s
		fwdMu.Unlock()
		return nil
	})

	// Accepted while leader, then leadership is lost before ProcessBatch sends anything.
	_, err := h.relay.Submit(provUser, provSig)
	require.NoError(t, err)
	_, err = h.relay.Submit(pendUser, pendSig)
	require.NoError(t, err)
	prov.Store(provUser, true)
	isLeader.Store(false)

	// Leader unreachable: nothing is lost, nothing is sent.
	fwdErr.Store(true)
	h.relay.ProcessBatch()
	h.relay.mu.Lock()
	require.Len(t, h.relay.entries, 2)
	for _, e := range h.relay.entries {
		assert.False(t, e.watchOnly)
	}
	h.relay.mu.Unlock()

	fwdErr.Store(false)
	h.relay.ProcessBatch()

	fwdMu.Lock()
	assert.Equal(t, provSig, forwarded[provUser])
	assert.Equal(t, pendSig, forwarded[pendUser])
	fwdMu.Unlock()
	assert.Equal(t, 0, h.parent.sendCount(), "a follower never sends to the Parent Chain")

	h.relay.mu.Lock()
	pe := h.relay.entries[provUser]
	require.NotNil(t, pe)
	assert.True(t, pe.watchOnly, "provisional account stays watched for lock co-signing")
	assert.Nil(t, pe.userSig)
	_, stillPending := h.relay.entries[pendUser]
	assert.False(t, stillPending, "non-provisional request is owned by the leader now")
	h.relay.mu.Unlock()

	recs, err := store.ScanAll()
	require.NoError(t, err)
	byUser := map[common.Address]*RelayRecord{}
	for _, r := range recs {
		byUser[r.User] = r
	}
	require.Contains(t, byUser, provUser)
	assert.True(t, byUser[provUser].WatchOnly)
	assert.NotContains(t, byUser, pendUser)

	// Already handed off: no repeated forwarding.
	fwdMu.Lock()
	forwarded = map[common.Address][]byte{}
	fwdMu.Unlock()
	h.relay.ProcessBatch()
	fwdMu.Lock()
	assert.Empty(t, forwarded)
	fwdMu.Unlock()
}

// TestRegistrationRelay_HandOffKeepsRequestWhenBecomingLeader: if this node becomes leader while handing off (the
// forwarder then reports success without any remote node owning the request), the owned request must be kept and
// sent by this node, never dropped.
func TestRegistrationRelay_HandOffKeepsRequestWhenBecomingLeader(t *testing.T) {
	for _, provisional := range []bool{false, true} {
		t.Run(fmt.Sprintf("provisional=%v", provisional), func(t *testing.T) {
			h := newRelayHarness()
			store := NewKVRelayStore(NewMemoryKVStore())
			require.NoError(t, h.relay.SetStore(store))
			user, sig := h.userSig(t)
			var prov atomic.Bool
			h.relay.SetProvisionalChecker(func(a common.Address) bool { return a == user && prov.Load() })
			var isLeader atomic.Bool
			isLeader.Store(true)
			h.relay.SetLeaderChecker(isLeader.Load)

			_, err := h.relay.Submit(user, sig)
			require.NoError(t, err)
			prov.Store(provisional)
			isLeader.Store(false)
			// Leadership comes back during the hand-off call, which then "succeeds" locally.
			h.relay.SetLeaderForwarder(func(common.Address, []byte) error {
				isLeader.Store(true)
				return nil
			})
			h.relay.ProcessBatch()

			h.relay.mu.Lock()
			e, ok := h.relay.entries[user]
			require.True(t, ok, "owned request must not be dropped")
			assert.False(t, e.watchOnly, "owned request must not be downgraded")
			assert.Equal(t, sig, e.userSig)
			h.relay.mu.Unlock()
			recs, err := store.ScanAll()
			require.NoError(t, err)
			require.Len(t, recs, 1)
			assert.False(t, recs[0].WatchOnly)

			for i := 0; i < 5 && h.parent.sendCount() == 0; i++ {
				h.relay.ProcessBatch()
			}
			require.Equal(t, 1, h.parent.sendCount(), "the node that is leader again must send the request")
			h.parent.mu.Lock()
			assert.Equal(t, sig, h.parent.sends[0].userSig)
			h.parent.mu.Unlock()
		})
	}
}

// TestRegistrationRelay_HandedOffAddressLeftInQueueIsNotSent: hand-off drains stale addresses from r.queue on
// followers; and even if a stale watch-only address is still present in r.queue when this node leads again before
// the Parent has the record, prepareRelay must not send a registration with an empty userSig.
func TestRegistrationRelay_HandedOffAddressLeftInQueueIsNotSent(t *testing.T) {
	h := newRelayHarness()
	user, sig := h.userSig(t)
	h.relay.SetProvisionalChecker(func(a common.Address) bool { return a == user })
	var isLeader atomic.Bool
	isLeader.Store(false)
	h.relay.SetLeaderChecker(isLeader.Load)
	h.relay.SetLeaderForwarder(func(common.Address, []byte) error { return nil })

	// An owned, queued, unsent request (accepted while leader).
	h.relay.mu.Lock()
	e := &relayEntry{user: user, userSig: append([]byte(nil), sig...), status: RegStatusPending, createdAt: time.Now()}
	h.relay.entries[user] = e
	require.True(t, h.relay.enqueueLocked(e))
	h.relay.mu.Unlock()

	h.relay.ProcessBatch() // follower: drains r.queue and hands off; entry becomes watch-only
	h.relay.mu.Lock()
	require.True(t, h.relay.entries[user].watchOnly)
	h.relay.mu.Unlock()
	require.Equal(t, 0, len(h.relay.queue), "follower ProcessBatch must drain stale addresses from r.queue")

	// Also verify the defense-in-depth guard in prepareRelay if a stale watch-only address is somehow queued.
	h.relay.queue <- user
	isLeader.Store(true)
	for i := 0; i < 5; i++ {
		h.relay.ProcessBatch()
	}
	assert.Equal(t, 0, h.parent.sendCount(), "a watch-only entry must never be sent to the Parent Chain")
}

// TestRegistrationRelay_FollowerDoesNotLeakQueueBeyondCapacity reproduces the production bug where a Raft follower
// receiving >1024 TCP RegisterAccount submissions permanently filled r.queue (defaultRelayQueueSize=1024) because
// followers never consume r.queue, causing every subsequent Submit to fail with ErrRegistrationBusy even after all
// previous accounts were handed off and confirmed.
func TestRegistrationRelay_FollowerDoesNotLeakQueueBeyondCapacity(t *testing.T) {
	h := newRelayHarness()
	store := NewKVRelayStore(NewMemoryKVStore())
	require.NoError(t, h.relay.SetStore(store))

	var isLeader atomic.Bool
	isLeader.Store(false)
	h.relay.SetLeaderChecker(isLeader.Load)

	var prov sync.Map
	h.relay.SetProvisionalChecker(func(a common.Address) bool { _, ok := prov.Load(a); return ok })

	var fwdMu sync.Mutex
	forwarded := make(map[common.Address][]byte)
	h.relay.SetLeaderForwarder(func(u common.Address, sig []byte) error {
		fwdMu.Lock()
		forwarded[u] = append([]byte(nil), sig...)
		fwdMu.Unlock()
		return nil
	})

	const total = defaultRelayQueueSize + 176 // 1200 > 1024
	users := make([]common.Address, 0, total)
	for i := 0; i < total; i++ {
		user, sig := h.userSig(t)
		users = append(users, user)

		res, err := h.relay.Submit(user, sig)
		require.NoErrorf(t, err, "follower Submit #%d must not fail with ErrRegistrationBusy", i)
		require.Equal(t, RegStatusPending, res.Status)
		assert.Equal(t, 0, len(h.relay.queue), "follower must never push into r.queue")

		// Half of the accounts become provisional on-chain before hand-off (kept as watchOnly until confirmed).
		if i%2 == 0 {
			prov.Store(user, true)
		}

		// Periodically run ProcessBatch as the background loop does.
		if (i+1)%relayBatchPerTick == 0 {
			h.relay.ProcessBatch()
		}
	}

	// Drain any remaining hand-offs.
	for i := 0; i < 30; i++ {
		h.relay.ProcessBatch()
	}

	fwdMu.Lock()
	assert.Len(t, forwarded, total, "every request submitted on follower must be handed off to leader")
	fwdMu.Unlock()
	assert.Equal(t, 0, len(h.relay.queue), "r.queue on follower must remain empty")
	assert.Equal(t, 0, h.parent.sendCount(), "follower must never send directly to Parent Chain")

	// Simulate on-chain confirmation for all accounts: watchOnly entries and store records must be fully freed.
	for _, u := range users {
		h.flags.Store(u, true)
		h.relay.markConfirmed(u)
	}

	h.relay.mu.Lock()
	assert.Empty(t, h.relay.entries, "all confirmed entries must be removed from memory")
	h.relay.mu.Unlock()

	recs, err := store.ScanAll()
	require.NoError(t, err)
	assert.Empty(t, recs, "all confirmed records must be removed from store")
	assert.Equal(t, 0, len(h.relay.queue))
}

// TestRegistrationRelay_FollowerAdoptsWatchWithoutLeakingQueue ensures adopting a watch-only provisional entry on a
// follower does not enqueue into r.queue, and hands it off to the leader cleanly.
func TestRegistrationRelay_FollowerAdoptsWatchWithoutLeakingQueue(t *testing.T) {
	h := newRelayHarness()
	h.relay.queue = make(chan common.Address, 2)

	var isLeader atomic.Bool
	isLeader.Store(false)
	h.relay.SetLeaderChecker(isLeader.Load)

	var prov sync.Map
	h.relay.SetProvisionalChecker(func(a common.Address) bool { _, ok := prov.Load(a); return ok })

	var fwdCount atomic.Int32
	h.relay.SetLeaderForwarder(func(common.Address, []byte) error {
		fwdCount.Add(1)
		return nil
	})

	for i := 0; i < 10; i++ {
		user, sig := h.userSig(t)
		prov.Store(user, true)
		h.relay.Watch(user, common.HexToHash("0x1234"))

		res, err := h.relay.Submit(user, sig)
		require.NoError(t, err)
		assert.Equal(t, RegStatusProvisional, res.Status)
		assert.Equal(t, 0, len(h.relay.queue), "adopting watch on follower must not enqueue into r.queue")

		h.relay.ProcessBatch()
	}
	assert.Equal(t, int32(10), fwdCount.Load())
	assert.Equal(t, 0, len(h.relay.queue))
}

// TestRegistrationRelay_LeaderStepDownDrainsStaleQueueAndRecoversOnReElection verifies that when a leader with a full
// r.queue steps down to follower, ProcessBatch drains r.queue without losing owned requests, both when hand-off
// succeeds and when hand-off fails and the node later regains leadership.
func TestRegistrationRelay_LeaderStepDownDrainsStaleQueueAndRecoversOnReElection(t *testing.T) {
	t.Run("handOffSucceeds", func(t *testing.T) {
		h := newRelayHarness()
		h.relay.queue = make(chan common.Address, 8)

		var isLeader atomic.Bool
		isLeader.Store(true)
		h.relay.SetLeaderChecker(isLeader.Load)

		var fwdMu sync.Mutex
		forwarded := map[common.Address]bool{}
		h.relay.SetLeaderForwarder(func(u common.Address, _ []byte) error {
			fwdMu.Lock()
			forwarded[u] = true
			fwdMu.Unlock()
			return nil
		})

		// Fill leader's queue completely (8/8).
		for i := 0; i < 8; i++ {
			u, sig := h.userSig(t)
			_, err := h.relay.Submit(u, sig)
			require.NoError(t, err)
		}
		require.Equal(t, 8, len(h.relay.queue))

		// Step down before ProcessBatch runs.
		isLeader.Store(false)
		h.relay.ProcessBatch()

		assert.Equal(t, 0, len(h.relay.queue), "stepping down to follower must drain r.queue")
		fwdMu.Lock()
		assert.Len(t, forwarded, 8)
		fwdMu.Unlock()

		// Follower must accept > queue capacity new submissions without ErrRegistrationBusy.
		for i := 0; i < 16; i++ {
			u, sig := h.userSig(t)
			_, err := h.relay.Submit(u, sig)
			require.NoError(t, err)
			h.relay.ProcessBatch()
		}
		fwdMu.Lock()
		assert.Len(t, forwarded, 24)
		fwdMu.Unlock()
		assert.Equal(t, 0, len(h.relay.queue))
	})

	t.Run("handOffFailsThenReElected", func(t *testing.T) {
		h := newRelayHarness()
		h.relay.queue = make(chan common.Address, 8)

		var isLeader atomic.Bool
		isLeader.Store(true)
		h.relay.SetLeaderChecker(isLeader.Load)
		h.relay.SetLeaderForwarder(func(common.Address, []byte) error {
			return errors.New("leader unreachable")
		})

		submitted := make([]common.Address, 8)
		for i := 0; i < 8; i++ {
			u, sig := h.userSig(t)
			submitted[i] = u
			_, err := h.relay.Submit(u, sig)
			require.NoError(t, err)
		}
		require.Equal(t, 8, len(h.relay.queue))

		// Lose leadership while new leader is unreachable.
		isLeader.Store(false)
		h.relay.ProcessBatch()

		assert.Equal(t, 0, len(h.relay.queue), "stale queue drained on follower")
		h.relay.mu.Lock()
		require.Len(t, h.relay.entries, 8, "owned entries must be preserved when hand-off fails")
		for _, u := range submitted {
			e := h.relay.entries[u]
			require.NotNil(t, e)
			assert.False(t, e.queued, "e.queued must be reset when queue is drained")
		}
		h.relay.mu.Unlock()

		// Regain leadership: requeueStalled must re-enqueue and send all 8 to Parent Chain.
		isLeader.Store(true)
		for i := 0; i < 5 && h.parent.sendCount() < 8; i++ {
			h.relay.ProcessBatch()
		}
		assert.Equal(t, 8, h.parent.sendCount(), "all 8 requests must be re-enqueued and sent after re-election")
	})
}

// TestRegistrationRelay_FollowerSubmitThenBecomeLeaderSendsAll verifies that requests accepted while a node is a
// follower (not pushed to r.queue) are re-enqueued by requeueStalled and sent if the node becomes leader before
// handOffToLeader runs.
func TestRegistrationRelay_FollowerSubmitThenBecomeLeaderSendsAll(t *testing.T) {
	h := newRelayHarness()
	h.relay.queue = make(chan common.Address, 8)

	var isLeader atomic.Bool
	isLeader.Store(false)
	h.relay.SetLeaderChecker(isLeader.Load)

	for i := 0; i < 6; i++ {
		u, sig := h.userSig(t)
		res, err := h.relay.Submit(u, sig)
		require.NoError(t, err)
		assert.Equal(t, RegStatusPending, res.Status)
	}
	require.Equal(t, 0, len(h.relay.queue))

	// Leadership flips before ProcessBatch runs: a single tick must re-enqueue and send all 6 immediately.
	isLeader.Store(true)
	h.relay.ProcessBatch()

	assert.Equal(t, 6, h.parent.sendCount(), "all 6 follower-accepted requests must be sent on the first leader tick")
}

// TestRegistrationRelay_ConfirmedEntryFreesQueueSlotImmediately verifies that when a queued account becomes confirmed
// (via markConfirmed), its slot in r.queue is freed immediately while preserving FIFO order for remaining pending
// accounts.
func TestRegistrationRelay_ConfirmedEntryFreesQueueSlotImmediately(t *testing.T) {
	h := newRelayHarness()
	h.relay.queue = make(chan common.Address, 4)
	store := NewKVRelayStore(NewMemoryKVStore())
	require.NoError(t, h.relay.SetStore(store))

	users := make([]common.Address, 4)
	for i := 0; i < 4; i++ {
		u, sig := h.userSig(t)
		users[i] = u
		_, err := h.relay.Submit(u, sig)
		require.NoError(t, err)
	}
	require.Equal(t, 4, len(h.relay.queue))

	// Confirm users[0] and users[2] while all 4 are still sitting in r.queue.
	h.flags.Store(users[0], true)
	h.relay.markConfirmed(users[0])
	h.flags.Store(users[2], true)
	h.relay.markConfirmed(users[2])

	assert.Equal(t, 2, len(h.relay.queue), "confirmed entries must free their r.queue slots immediately")

	// Queue now has 2 free slots: submitting 2 new users must succeed without ErrRegistrationBusy.
	newUsers := make([]common.Address, 2)
	for i := 0; i < 2; i++ {
		u, sig := h.userSig(t)
		newUsers[i] = u
		_, err := h.relay.Submit(u, sig)
		require.NoError(t, err)
	}
	assert.Equal(t, 4, len(h.relay.queue))

	// ProcessBatch must send the 2 remaining + 2 new in FIFO order, and never the 2 confirmed accounts.
	h.relay.ProcessBatch()
	require.Equal(t, 4, h.parent.sendCount())
	h.parent.mu.Lock()
	gotOrder := []common.Address{
		h.parent.sends[0].user,
		h.parent.sends[1].user,
		h.parent.sends[2].user,
		h.parent.sends[3].user,
	}
	h.parent.mu.Unlock()
	expectedOrder := []common.Address{users[1], users[3], newUsers[0], newUsers[1]}
	assert.Equal(t, expectedOrder, gotOrder, "FIFO order of remaining pending requests must be preserved")
}

// TestRegistrationRelay_EnqueueCompactsStaleQueueEntriesOnFull verifies that enqueueLocked compacts stale queue items
// (deleted, watch-only, submitted, or terminal entries) when r.queue is full, while still returning ErrRegistrationBusy
// when all queue slots hold genuinely active unsent owned requests.
func TestRegistrationRelay_EnqueueCompactsStaleQueueEntriesOnFull(t *testing.T) {
	h := newRelayHarness()
	h.relay.queue = make(chan common.Address, 4)
	store := NewKVRelayStore(NewMemoryKVStore())
	require.NoError(t, h.relay.SetStore(store))

	users := make([]common.Address, 4)
	for i := 0; i < 4; i++ {
		u, sig := h.userSig(t)
		users[i] = u
		_, err := h.relay.Submit(u, sig)
		require.NoError(t, err)
	}
	require.Equal(t, 4, len(h.relay.queue))

	// Turn 3 of the 4 queued entries stale in different ways without popping r.queue directly:
	// - users[0]: deleted from r.entries
	// - users[1]: transitioned to watchOnly
	// - users[2]: marked FAILED
	// - users[3]: remains active PENDING
	h.relay.mu.Lock()
	delete(h.relay.entries, users[0])
	h.relay.entries[users[1]].watchOnly = true
	h.relay.entries[users[2]].status = RegStatusFailed
	h.relay.mu.Unlock()

	// Submitting 3 new users must compact out the 3 stale entries and succeed (total active = 4/4).
	for i := 0; i < 3; i++ {
		u, sig := h.userSig(t)
		_, err := h.relay.Submit(u, sig)
		require.NoErrorf(t, err, "new submission #%d should succeed after compacting stale entries", i)
	}
	assert.Equal(t, 4, len(h.relay.queue))

	// A 5th active unsent request when all 4 slots are genuinely active must still return ErrRegistrationBusy
	// and leave no orphan record in store.
	overflowUser, overflowSig := h.userSig(t)
	_, err := h.relay.Submit(overflowUser, overflowSig)
	require.ErrorIs(t, err, ErrRegistrationBusy)

	_, foundInStore, sErr := store.Get(overflowUser)
	require.NoError(t, sErr)
	assert.False(t, foundInStore, "rejected busy request must not leave an orphan in store")
}

// TestRegistrationRelay_ConcurrentFollowerSubmitsAndLeadershipFlips exercises concurrent Submit, ProcessBatch, Status,
// and Raft leadership transitions under the race detector to guarantee no data races, no ErrRegistrationBusy due to
// stale follower queue entries, and no lost registrations.
func TestRegistrationRelay_ConcurrentFollowerSubmitsAndLeadershipFlips(t *testing.T) {
	h := newRelayHarness()
	h.relay.queue = make(chan common.Address, 32)
	store := NewKVRelayStore(NewMemoryKVStore())
	require.NoError(t, h.relay.SetStore(store))

	var isLeader atomic.Bool
	isLeader.Store(false)
	h.relay.SetLeaderChecker(isLeader.Load)

	var handledMu sync.Mutex
	handled := make(map[common.Address]bool)
	h.parent.onSend = func(user common.Address) {
		handledMu.Lock()
		handled[user] = true
		handledMu.Unlock()
		h.flags.Store(user, true)
	}
	h.relay.SetLeaderForwarder(func(u common.Address, _ []byte) error {
		handledMu.Lock()
		handled[u] = true
		handledMu.Unlock()
		h.flags.Store(u, true)
		return nil
	})

	const numUsers = 160 // 5x queue size (32)
	users := make([]common.Address, numUsers)
	sigs := make([][]byte, numUsers)
	for i := 0; i < numUsers; i++ {
		users[i], sigs[i] = h.userSig(t)
	}

	stopCh := make(chan struct{})
	var bgWg sync.WaitGroup

	// Background ProcessBatch loop.
	bgWg.Add(1)
	go func() {
		defer bgWg.Done()
		for {
			select {
			case <-stopCh:
				return
			default:
				h.relay.ProcessBatch()
				time.Sleep(time.Millisecond)
			}
		}
	}()

	// Background leadership flipper.
	bgWg.Add(1)
	go func() {
		defer bgWg.Done()
		for {
			select {
			case <-stopCh:
				return
			default:
				isLeader.Store(!isLeader.Load())
				time.Sleep(3 * time.Millisecond)
			}
		}
	}()

	// Concurrent submitters + status readers.
	var submitWg sync.WaitGroup
	const workers = 4
	for w := 0; w < workers; w++ {
		submitWg.Add(1)
		go func(workerID int) {
			defer submitWg.Done()
			for i := workerID; i < numUsers; i += workers {
				for attempt := 0; attempt < 50; attempt++ {
					_, err := h.relay.Submit(users[i], sigs[i])
					if err == nil {
						break
					}
					if errors.Is(err, ErrRegistrationBusy) {
						time.Sleep(2 * time.Millisecond)
						continue
					}
					t.Errorf("unexpected submit error for user %d: %v", i, err)
					return
				}
				_ = h.relay.Status(users[i])
			}
		}(w)
	}

	submitWg.Wait()
	close(stopCh)
	bgWg.Wait()

	// Settle remaining pending entries deterministically as leader.
	isLeader.Store(true)
	for i := 0; i < 40; i++ {
		h.relay.ProcessBatch()
	}

	handledMu.Lock()
	defer handledMu.Unlock()
	assert.Len(t, handled, numUsers, "every submitted user must be either handed off to leader or sent to Parent Chain")
}
