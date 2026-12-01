package main

import (
	"context"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meta-node-blockchain/meta-node/pkg/bls"
	cm "github.com/meta-node-blockchain/meta-node/pkg/common"
	"github.com/meta-node-blockchain/meta-node/pkg/config"
	"github.com/meta-node-blockchain/meta-node/pkg/parentchain"
	"github.com/meta-node-blockchain/meta-node/pkg/rollup"
	"github.com/meta-node-blockchain/meta-node/pkg/rollup/raftfeed"
)

type apiFakeParent struct {
	mu       sync.Mutex
	registry map[common.Address]cm.PublicKey
	sends    int
}

func (p *apiFakeParent) SendRegisterAccount(common.Address, cm.PublicKey, []byte, cm.Sign) (common.Hash, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sends++
	return common.Hash{1}, nil
}

func (p *apiFakeParent) GetAccountRegistry(a common.Address) (cm.PublicKey, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	k, ok := p.registry[a]
	return k, ok, nil
}

func (p *apiFakeParent) GetReceipt(txHash common.Hash) (*parentchain.Receipt, bool, error) {
	return &parentchain.Receipt{TxHash: txHash, Status: 1}, true, nil
}

func (p *apiFakeParent) ReportTxFailure(common.Hash) {}

type regAPIHarness struct {
	api    *MtnAPI
	parent *apiFakeParent
	kp     *bls.KeyPair
	flags  sync.Map
}

func newRegAPIHarness(gate bool) *regAPIHarness {
	h := &regAPIHarness{parent: &apiFakeParent{registry: map[common.Address]cm.PublicKey{}}, kp: bls.GenerateKeyPair()}
	cfg := &config.SimpleChainConfig{ChainId: big.NewInt(991)}
	if gate {
		cfg.TxSignatureMode = config.TxSignatureModeSecp
		cfg.AccountGate = config.AccountGateParentRegistered
	}
	relay := rollup.NewRegistrationRelay(h.parent, h.kp.PublicKey(),
		func(d []byte) cm.Sign { return bls.Sign(h.kp.PrivateKey(), d) },
		func(a common.Address) bool { v, ok := h.flags.Load(a); return ok && v.(bool) })
	h.api = &MtnAPI{App: &App{config: cfg, regRelay: relay}}
	return h
}

func (h *regAPIHarness) sign(t *testing.T) (common.Address, hexutil.Bytes, *RegistrationMessage) {
	t.Helper()
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	addr := crypto.PubkeyToAddress(key.PublicKey)
	msg, err := h.api.GetRegistrationMessage(addr)
	require.NoError(t, err)
	hash, err := hexutil.Decode(msg.HashToSign)
	require.NoError(t, err)
	sig, err := crypto.Sign(hash, key)
	require.NoError(t, err)
	return addr, sig, msg
}

// Everything is refused when the gate is off, so a legacy chain exposes no registration surface.
func TestRegistrationAPI_DisabledWhenGateOff(t *testing.T) {
	h := newRegAPIHarness(false)
	_, err := h.api.GetClusterIdentity()
	assert.ErrorIs(t, err, errRegistrationDisabled)
	_, err = h.api.GetRegistrationMessage(common.Address{1})
	assert.ErrorIs(t, err, errRegistrationDisabled)
	_, err = h.api.RegisterAccount(context.Background(), common.Address{1}, make([]byte, 65))
	assert.ErrorIs(t, err, errRegistrationDisabled)
	_, err = h.api.GetRegistrationStatus(common.Address{1})
	assert.ErrorIs(t, err, errRegistrationDisabled)

	// and a node without a relay at all
	none := &MtnAPI{App: &App{config: &config.SimpleChainConfig{ChainId: big.NewInt(1), TxSignatureMode: config.TxSignatureModeSecp, AccountGate: config.AccountGateParentRegistered}}}
	_, err = none.GetClusterIdentity()
	assert.ErrorIs(t, err, errRegistrationDisabled)
	_, err = (&MtnAPI{}).RegisterAccount(context.Background(), common.Address{1}, nil)
	assert.ErrorIs(t, err, errRegistrationDisabled)
}

func TestRegistrationAPI_ClusterIdentityAndMessage(t *testing.T) {
	h := newRegAPIHarness(true)
	id, err := h.api.GetClusterIdentity()
	require.NoError(t, err)
	assert.Equal(t, "0x"+common.Bytes2Hex(h.kp.PublicKey().Bytes()), id.ClusterKey)
	assert.Equal(t, uint64(991), id.ChainID)
	assert.True(t, id.AccountGate)
	assert.Equal(t, string(parentchain.RegisterAccountDomainTag), id.MessageTag)

	addr := common.HexToAddress("0x00000000000000000000000000000000000000aa")
	msg, err := h.api.GetRegistrationMessage(addr)
	require.NoError(t, err)
	want := parentchain.ComputeRegisterAccountMessage(addr, h.kp.PublicKey())
	assert.Equal(t, hexutil.Encode(want), msg.Digest, "the digest is exactly what the parent chain verifies")
	assert.Equal(t, hexutil.Encode(crypto.Keccak256(want)), msg.HashToSign)
}

func TestRegistrationAPI_RegisterThenStatusFlow(t *testing.T) {
	h := newRegAPIHarness(true)
	addr, sig, _ := h.sign(t)

	st, err := h.api.GetRegistrationStatus(addr)
	require.NoError(t, err)
	assert.Equal(t, "NONE", st.Status)

	info, err := h.api.RegisterAccount(context.Background(), addr, sig)
	require.NoError(t, err)
	assert.Equal(t, "PENDING", info.Status)

	// the relay finishes the job without the user doing anything else
	h.api.App.regRelay.ProcessBatch()
	assert.Equal(t, 1, h.parent.sends)
	h.parent.mu.Lock()
	h.parent.registry[addr] = h.kp.PublicKey()
	h.parent.mu.Unlock()
	h.api.App.regRelay.ProcessBatch()
	st, _ = h.api.GetRegistrationStatus(addr)
	assert.Equal(t, "PENDING", st.Status)

	h.flags.Store(addr, true) // the ordered registration event sets the on-chain flag
	st, _ = h.api.GetRegistrationStatus(addr)
	assert.Equal(t, "CONFIRMED", st.Status)
	again, err := h.api.RegisterAccount(context.Background(), addr, sig)
	require.NoError(t, err)
	assert.Equal(t, "CONFIRMED", again.Status, "resubmitting a confirmed account is a harmless no-op")
}

func TestRegistrationAPI_RejectsInvalidSignatureAndReportsLoser(t *testing.T) {
	h := newRegAPIHarness(true)
	addr, sig, _ := h.sign(t)

	bad := append(hexutil.Bytes(nil), sig...)
	bad[10] ^= 0xFF
	_, err := h.api.RegisterAccount(context.Background(), addr, bad)
	assert.Error(t, err)
	_, err = h.api.RegisterAccount(context.Background(), addr, sig[:60])
	assert.Error(t, err)

	winner := bls.GenerateKeyPair().PublicKey()
	h.parent.registry[addr] = winner
	_, err = h.api.RegisterAccount(context.Background(), addr, sig)
	require.NoError(t, err)
	h.api.App.regRelay.ProcessBatch()
	st, err := h.api.GetRegistrationStatus(addr)
	require.NoError(t, err)
	assert.Equal(t, "REJECTED", st.Status)
	assert.Equal(t, "0x"+common.Bytes2Hex(winner.Bytes()), st.HomeCluster)
	assert.Equal(t, 0, h.parent.sends)
}

func TestRegistrationAPI_FollowerForwardsToLeaderAndFallbacksStatus(t *testing.T) {
	h := newRegAPIHarness(true)
	addr, sig, _ := h.sign(t)

	origEnabled, origLeader := raftRegEnabledFn, raftRegIsLeaderFn
	origFwd, origStatus := raftRegForwardFn, raftRegStatusFn
	t.Cleanup(func() {
		raftRegEnabledFn = origEnabled
		raftRegIsLeaderFn = origLeader
		raftRegForwardFn = origFwd
		raftRegStatusFn = origStatus
	})

	raftRegEnabledFn = func() bool { return true }
	raftRegIsLeaderFn = func() bool { return false }

	forwarded := 0
	raftRegForwardFn = func(a common.Address, s []byte) (raftfeed.RegistrationStatusResult, error) {
		forwarded++
		assert.Equal(t, addr, a)
		assert.Equal(t, []byte(sig), s)
		return raftfeed.RegistrationStatusResult{Status: "PENDING"}, nil
	}
	raftRegStatusFn = func(a common.Address) (raftfeed.RegistrationStatusResult, error) {
		assert.Equal(t, addr, a)
		return raftfeed.RegistrationStatusResult{Status: "PENDING", Reason: "on-leader"}, nil
	}

	info, err := h.api.RegisterAccount(context.Background(), addr, sig)
	require.NoError(t, err)
	assert.Equal(t, 1, forwarded)
	assert.Equal(t, "PENDING", info.Status)

	// Follower's local relay has NONE -> falls back to leader status.
	st, err := h.api.GetRegistrationStatus(addr)
	require.NoError(t, err)
	assert.Equal(t, "PENDING", st.Status)
	assert.Equal(t, "on-leader", st.Reason)

	// Once follower sees local CONFIRMED flag, local status wins without overwriting.
	h.flags.Store(addr, true)
	st, err = h.api.GetRegistrationStatus(addr)
	require.NoError(t, err)
	assert.Equal(t, "CONFIRMED", st.Status)
}

type fakeSelfRegParent struct {
	registered   bool
	checkErr     error
	acctErr      error
	clusterErr   error
	acctCalls    int
	clusterCalls int
}

func (f *fakeSelfRegParent) GetAccountRegistry(common.Address) (cm.PublicKey, bool, error) {
	return cm.PublicKey{}, f.registered, f.checkErr
}

func (f *fakeSelfRegParent) SendRegisterAccount(common.Address, cm.PublicKey, []byte, cm.Sign) (common.Hash, error) {
	f.acctCalls++
	if f.acctErr != nil {
		return common.Hash{}, f.acctErr
	}
	return common.Hash{1}, nil
}

func (f *fakeSelfRegParent) SendRegisterCluster(uint64) (common.Hash, error) {
	f.clusterCalls++
	if f.clusterErr != nil {
		return common.Hash{}, f.clusterErr
	}
	return common.Hash{2}, nil
}

func TestNodeSelfRegistrar_IndependentAndRetriesOnFailure(t *testing.T) {
	kp := bls.GenerateKeyPair()

	// 1. Account already registered -> skips SendRegisterAccount, still registers cluster once, then skips both.
	already := &fakeSelfRegParent{registered: true}
	r1 := &nodeSelfRegistrar{}
	r1.ensure(already, kp.Address(), kp.PublicKey(), cm.Sign{}, 991)
	assert.Equal(t, 0, already.acctCalls)
	assert.Equal(t, 1, already.clusterCalls)
	r1.ensure(already, kp.Address(), kp.PublicKey(), cm.Sign{}, 991)
	assert.Equal(t, 0, already.acctCalls)
	assert.Equal(t, 1, already.clusterCalls)

	// 2. Partial/total failure retries only what has not succeeded yet across subsequent leadership transitions.
	flaky := &fakeSelfRegParent{
		registered: false,
		acctErr:    errors.New("parent timeout"),
		clusterErr: errors.New("parent timeout"),
	}
	r2 := &nodeSelfRegistrar{}
	r2.ensure(flaky, kp.Address(), kp.PublicKey(), cm.Sign{}, 991)
	assert.Equal(t, 1, flaky.acctCalls)
	assert.Equal(t, 1, flaky.clusterCalls)

	// Account succeeds now, cluster still fails.
	flaky.acctErr = nil
	r2.ensure(flaky, kp.Address(), kp.PublicKey(), cm.Sign{}, 991)
	assert.Equal(t, 2, flaky.acctCalls)
	assert.Equal(t, 2, flaky.clusterCalls)

	// Next leader transition: account is NOT resent; only cluster retries and succeeds.
	flaky.clusterErr = nil
	r2.ensure(flaky, kp.Address(), kp.PublicKey(), cm.Sign{}, 991)
	assert.Equal(t, 2, flaky.acctCalls)
	assert.Equal(t, 3, flaky.clusterCalls)

	// Once both succeeded, further transitions are no-ops.
	r2.ensure(flaky, kp.Address(), kp.PublicKey(), cm.Sign{}, 991)
	assert.Equal(t, 2, flaky.acctCalls)
	assert.Equal(t, 3, flaky.clusterCalls)
}

func TestRaftReadinessStatus_OnlyUnhealthyWhenIsolatedOrFailed(t *testing.T) {
	ok, st := raftReadinessStatus(false, true, true, true)
	assert.True(t, ok)
	assert.Empty(t, st)

	ok, st = raftReadinessStatus(true, false, true, true)
	assert.True(t, ok)
	assert.Empty(t, st)

	// Healthy node (even if queue saturated / electing / draining): must remain 200 OK.
	ok, st = raftReadinessStatus(true, true, false, false)
	assert.True(t, ok)
	assert.Equal(t, "ok", st)

	ok, st = raftReadinessStatus(true, true, true, false)
	assert.False(t, ok)
	assert.Equal(t, "isolated", st)

	ok, st = raftReadinessStatus(true, true, false, true)
	assert.False(t, ok)
	assert.Equal(t, "failed", st)
}

func TestPublicCORS_MaxAge(t *testing.T) {
	handler := publicCORSHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodOptions, "/", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNoContent, rec.Code)
	assert.Equal(t, "*", rec.Header().Get("Access-Control-Allow-Origin"))
	assert.Equal(t, "7200", rec.Header().Get("Access-Control-Max-Age"))

	// Admin/non-public endpoints must not get CORS headers.
	reqAdmin := httptest.NewRequest(http.MethodPost, "/admin", nil)
	recAdmin := httptest.NewRecorder()
	handler.ServeHTTP(recAdmin, reqAdmin)
	assert.Empty(t, recAdmin.Header().Get("Access-Control-Allow-Origin"))
	assert.Empty(t, recAdmin.Header().Get("Access-Control-Max-Age"))
}

func TestStaticNetAndWeb3RPC(t *testing.T) {
	srv := rpc.NewServer()
	meta := &MetaAPI{App: &App{config: &config.SimpleChainConfig{ChainId: big.NewInt(991)}}}
	meta.initCaches()
	require.NoError(t, srv.RegisterName("eth", meta))
	require.NoError(t, srv.RegisterName("net", &NetAPI{version: "991"}))
	require.NoError(t, srv.RegisterName("web3", &Web3API{clientVersion: "MetaNode/v1.0.0"}))

	cl := rpc.DialInProc(srv)
	defer cl.Close()

	var chainHex string
	require.NoError(t, cl.Call(&chainHex, "eth_chainId"))
	assert.Equal(t, "0x3df", chainHex)

	var netVer string
	require.NoError(t, cl.Call(&netVer, "net_version"))
	assert.Equal(t, "991", netVer)

	var clientVer string
	require.NoError(t, cl.Call(&clientVer, "web3_clientVersion"))
	assert.Equal(t, "MetaNode/v1.0.0", clientVer)
}
