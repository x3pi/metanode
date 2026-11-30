package parentchain

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/meta-node-blockchain/meta-node/pkg/bls"
	cm "github.com/meta-node-blockchain/meta-node/pkg/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// T-C1: 4 nodes, 1 lies/diverges => QuorumClient filters out the minority and accepts honest majority.
func TestQuorumClient_T_C1_OneNodeLies(t *testing.T) {
	bls.Init()

	honestStatus := ChainStatus{
		ChainID:   991,
		LastBlock: 10,
		LastHash:  common.HexToHash("0x1111111111111111111111111111111111111111111111111111111111111111"),
		StateRoot: common.HexToHash("0x2222222222222222222222222222222222222222222222222222222222222222"),
	}
	dishonestStatus := ChainStatus{
		ChainID:   999,
		LastBlock: 9,
		LastHash:  common.HexToHash("0x9999999999999999999999999999999999999999999999999999999999999999"),
		StateRoot: common.HexToHash("0x8888888888888888888888888888888888888888888888888888888888888888"),
	}

	createMockServer := func(st ChainStatus) *httptest.Server {
		mux := http.NewServeMux()
		mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(st)
		})
		return httptest.NewServer(mux)
	}

	s0 := createMockServer(honestStatus)
	defer s0.Close()
	s1 := createMockServer(honestStatus)
	defer s1.Close()
	s2 := createMockServer(honestStatus)
	defer s2.Close()
	s3 := createMockServer(dishonestStatus) // 1 lying node
	defer s3.Close()

	qc := NewQuorumClient([]string{s0.URL, s1.URL, s2.URL, s3.URL}, cm.PrivateKey{}, cm.PublicKey{})
	st, err := qc.GetStatus()
	require.NoError(t, err)
	assert.Equal(t, uint64(991), st.ChainID)
	assert.Equal(t, honestStatus.LastBlock, st.LastBlock)
	assert.Equal(t, honestStatus.LastHash, st.LastHash)
	assert.Equal(t, honestStatus.StateRoot, st.StateRoot)
}

// T-C2: 4 nodes, 2 lie/diverge (split/no quorum >= 2f+1 or >= f+1 agreement) => returns error, never accepts falsehood.
func TestQuorumClient_T_C2_TwoNodesLieNoQuorum(t *testing.T) {
	statusA := ChainStatus{LastBlock: 10, LastHash: common.HexToHash("0xaaaa")}
	statusB := ChainStatus{LastBlock: 11, LastHash: common.HexToHash("0xbbbb")}
	statusC := ChainStatus{LastBlock: 12, LastHash: common.HexToHash("0xcccc")}
	statusD := ChainStatus{LastBlock: 13, LastHash: common.HexToHash("0xdddd")}

	createMockServer := func(st ChainStatus) *httptest.Server {
		mux := http.NewServeMux()
		mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(st)
		})
		return httptest.NewServer(mux)
	}

	s0 := createMockServer(statusA)
	defer s0.Close()
	s1 := createMockServer(statusB)
	defer s1.Close()
	s2 := createMockServer(statusC)
	defer s2.Close()
	s3 := createMockServer(statusD)
	defer s3.Close()

	qc := NewQuorumClient([]string{s0.URL, s1.URL, s2.URL, s3.URL}, cm.PrivateKey{}, cm.PublicKey{})
	_, err := qc.GetStatus()
	assert.Error(t, err)
	assert.ErrorIs(t, err, ErrQuorumNotReached)
}

// T-C3: Fake/invalid Merkle proof is rejected cryptographically.
func TestQuorumClient_T_C3_FakeProofRejected(t *testing.T) {
	fakeProof := ProofResult{
		Key:       common.HexToHash("0x1234"),
		Proof:     []byte("invalid-garbage-proof-bytes"),
		StateRoot: common.HexToHash("0x2222222222222222222222222222222222222222222222222222222222222222"),
		Verified:  false,
	}

	createMockServer := func() *httptest.Server {
		mux := http.NewServeMux()
		mux.HandleFunc("/proof", func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(fakeProof)
		})
		return httptest.NewServer(mux)
	}

	s0 := createMockServer()
	defer s0.Close()
	s1 := createMockServer()
	defer s1.Close()

	qc := NewQuorumClient([]string{s0.URL, s1.URL}, cm.PrivateKey{}, cm.PublicKey{})
	var key [32]byte
	copy(key[:], common.HexToHash("0x1234").Bytes())
	_, err := qc.GetProof(key)
	assert.Error(t, err)
	assert.ErrorIs(t, err, ErrProofVerification)
}

// TestQuorumClient_ConcurrentNonceOrdering: N concurrent goroutines sending transactions
// must receive strictly sequential nonces without duplicates or gaps.
func TestQuorumClient_ConcurrentNonceOrdering(t *testing.T) {
	kp := bls.GenerateKeyPair()
	pub := kp.PublicKey()
	priv := kp.PrivateKey()

	var mu sync.Mutex
	var receivedNonces []uint64

	mux := http.NewServeMux()
	mux.HandleFunc("/seq", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{"seq": 0})
	})
	mux.HandleFunc("/nonce", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{"nonce": 0})
	})
	mux.HandleFunc("/send_raw_transaction", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			RawTx string `json:"raw_tx"`
			Data  string `json:"data"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		rawHex := req.RawTx
		if rawHex == "" {
			rawHex = req.Data
		}
		_, _ = hex.DecodeString(rawHex[2:])

		mu.Lock()
		// Mock accept
		mu.Unlock()

		json.NewEncoder(w).Encode(map[string]interface{}{
			"tx_hash": "0x1234",
			"status":  "queued",
		})
	})

	ts := httptest.NewServer(mux)
	defer ts.Close()

	qc := NewQuorumClient([]string{ts.URL}, priv, pub)

	// Test sequential nonces via getNextNonce
	numTxs := 50
	var wg sync.WaitGroup
	wg.Add(numTxs)

	var recordedNonces sync.Map

	for i := 0; i < numTxs; i++ {
		go func() {
			defer wg.Done()
			n, err := qc.getNextNonce()
			if err == nil {
				recordedNonces.Store(n, true)
			}
		}()
	}
	wg.Wait()

	// Verify all nonces from 0 to 49 exist exactly once
	for i := uint64(0); i < uint64(numTxs); i++ {
		_, ok := recordedNonces.Load(i)
		assert.True(t, ok, fmt.Sprintf("Nonce %d must exist without missing gaps", i))
	}
	_ = receivedNonces
}

// nonceServer serves /nonce (fixed value) and /receipt (found=true with the given status when failedReceipt).
func nonceServer(nonce uint64, failedReceipt bool) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/nonce", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{"nonce": nonce})
	})
	mux.HandleFunc("/receipt", func(w http.ResponseWriter, r *http.Request) {
		if !failedReceipt {
			json.NewEncoder(w).Encode(map[string]interface{}{"found": false})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"found": true, "receipt": map[string]interface{}{"Status": 0, "ErrorCode": 103}})
	})
	return httptest.NewServer(mux)
}

// The next nonce must come from the committed sender nonce (not FloatSeq), and pipelined sends continue from it.
func TestQuorumClient_NonceFromChainAndPipelining(t *testing.T) {
	kp := bls.GenerateKeyPair()
	ts := nonceServer(5, false)
	defer ts.Close()
	qc := NewQuorumClient([]string{ts.URL}, kp.PrivateKey(), kp.PublicKey())

	for want := uint64(5); want < 8; want++ {
		got, err := qc.getNextNonce()
		assert.NoError(t, err)
		assert.Equal(t, want, got, "chain nonce is 5 and nothing committed yet: nonces must pipeline 5,6,7")
	}
}

// A failed last transaction (status 0 receipt) must make the client fall back to the committed nonce.
func TestQuorumClient_NonceResetsAfterFailedTx(t *testing.T) {
	kp := bls.GenerateKeyPair()
	ts := nonceServer(5, true)
	defer ts.Close()
	qc := NewQuorumClient([]string{ts.URL}, kp.PrivateKey(), kp.PublicKey())

	n, _ := qc.getNextNonce()
	assert.Equal(t, uint64(5), n)
	qc.RecordSentTx(5, common.HexToHash("0x01"))
	n, _ = qc.getNextNonce()
	assert.Equal(t, uint64(5), n, "last tx failed on chain: must restart from the committed nonce, not 6")
}

// TestQuorumClient_NonceGapRecovery_MiddleTxRejected reproduces the nonce gap bug:
// Client sends N, N+1, N+2. N commits, N+1 fails/rejected in block with errCode=103,
// but N+2 is already sent. Client must NOT advance to N+3, but must recover and reset to N+1.
func TestQuorumClient_NonceGapRecovery_MiddleTxRejected(t *testing.T) {
	kp := bls.GenerateKeyPair()
	receipts := map[common.Hash]*Receipt{}
	var mu sync.Mutex
	committedNonce := uint64(10)

	mux := http.NewServeMux()
	mux.HandleFunc("/nonce", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		json.NewEncoder(w).Encode(map[string]interface{}{"nonce": committedNonce})
	})
	mux.HandleFunc("/receipt", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		txHashStr := r.URL.Query().Get("hash")
		if txHashStr == "" {
			txHashStr = r.URL.Query().Get("tx_hash")
		}
		h := common.HexToHash(txHashStr)
		if rcpt, ok := receipts[h]; ok {
			json.NewEncoder(w).Encode(map[string]interface{}{"found": true, "receipt": rcpt})
		} else {
			json.NewEncoder(w).Encode(map[string]interface{}{"found": false})
		}
	})

	ts := httptest.NewServer(mux)
	defer ts.Close()

	qc := NewQuorumClient([]string{ts.URL}, kp.PrivateKey(), kp.PublicKey())

	// Step 1: Send Tx N (10)
	n1, err := qc.getNextNonce()
	require.NoError(t, err)
	assert.Equal(t, uint64(10), n1)
	tx1Hash := common.HexToHash("0x1010")
	qc.RecordSentTx(n1, tx1Hash)

	// Tx 10 commits on parent -> committedNonce becomes 11
	mu.Lock()
	committedNonce = 11
	receipts[tx1Hash] = &Receipt{TxHash: tx1Hash, Status: 1}
	mu.Unlock()

	// Step 2: Send Tx N+1 (11)
	n2, err := qc.getNextNonce()
	require.NoError(t, err)
	assert.Equal(t, uint64(11), n2)
	tx2Hash := common.HexToHash("0x1111")
	qc.RecordSentTx(n2, tx2Hash)

	// Step 3: Send Tx N+2 (12) while Tx 11 is in-flight
	n3, err := qc.getNextNonce()
	require.NoError(t, err)
	assert.Equal(t, uint64(12), n3)
	tx3Hash := common.HexToHash("0x1212")
	qc.RecordSentTx(n3, tx3Hash)

	// Now: Tx 11 is rejected on parent! (Status: 0, ErrorCode: 103)
	// Tx 12 is still pending, committedNonce remains 11
	mu.Lock()
	receipts[tx2Hash] = &Receipt{TxHash: tx2Hash, Status: 0, ErrorCode: 103}
	mu.Unlock()

	// Step 4: getNextNonce() must NOT continue to 13!
	// It MUST detect that in-flight Tx 11 failed and reset to committedNonce 11!
	n4, err := qc.getNextNonce()
	require.NoError(t, err)
	assert.Equal(t, uint64(11), n4, "Tx 11 failed in-flight: next nonce must reset to committed nonce 11, not advance to 13")
}

func TestQuorumClient_ReportTxFailure_SelectivePurge(t *testing.T) {
	kp := bls.GenerateKeyPair()
	var mu sync.Mutex
	committedNonce := uint64(10)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		json.NewEncoder(w).Encode(map[string]interface{}{"nonce": committedNonce})
	}))
	defer ts.Close()

	qc := NewQuorumClient([]string{ts.URL}, kp.PrivateKey(), kp.PublicKey())

	// Step 1: Send tx 10, 11, 12
	n1, err := qc.getNextNonce()
	require.NoError(t, err)
	assert.Equal(t, uint64(10), n1)
	tx1 := common.HexToHash("0x1010")
	qc.RecordSentTx(n1, tx1)

	n2, err := qc.getNextNonce()
	require.NoError(t, err)
	assert.Equal(t, uint64(11), n2)
	tx2 := common.HexToHash("0x1111")
	qc.RecordSentTx(n2, tx2)

	n3, err := qc.getNextNonce()
	require.NoError(t, err)
	assert.Equal(t, uint64(12), n3)
	tx3 := common.HexToHash("0x1212")
	qc.RecordSentTx(n3, tx3)

	// Report failure of tx2 (nonce 11)
	qc.ReportTxFailure(tx2)

	// In-flight list must retain tx 10, but purge tx 11 and tx 12
	qc.nonceMu.Lock()
	assert.Len(t, qc.inFlight, 1)
	assert.Equal(t, uint64(10), qc.inFlight[0].nonce)
	assert.Equal(t, uint64(10), qc.lastSent)
	qc.nonceMu.Unlock()

	// Next nonce should be 11 (re-filling the gap)
	nNext, err := qc.getNextNonce()
	require.NoError(t, err)
	assert.Equal(t, uint64(11), nNext)
}

// One lying node reporting a huge nonce must not inflate the result (f=1 of 4: use the (f+1)-th largest).
func TestQuorumClient_NonceIgnoresLyingNode(t *testing.T) {
	kp := bls.GenerateKeyPair()
	var urls []string
	for _, v := range []uint64{7, 7, 7, 999999} {
		ts := nonceServer(v, false)
		defer ts.Close()
		urls = append(urls, ts.URL)
	}
	qc := NewQuorumClient(urls, kp.PrivateKey(), kp.PublicKey())
	n, err := qc.getNextNonce()
	assert.NoError(t, err)
	assert.Equal(t, uint64(7), n)
}

// Q1: Quorum verification tests for GetInboundAccountRegistrations

func TestQuorumClient_AccountRegistrations_OneNodeLies(t *testing.T) {
	clusterKp := bls.GenerateKeyPair()
	_, userAddr1 := generateECDSAKey()
	_, userAddr2 := generateECDSAKey()

	honestEvents := []*AccountRegisteredEvent{
		{Seq: 0, UserAddress: userAddr1, ClusterKey: clusterKp.PublicKey()},
	}
	dishonestEvents := []*AccountRegisteredEvent{
		{Seq: 0, UserAddress: userAddr2, ClusterKey: clusterKp.PublicKey()},
	}

	createMockRegServer := func(events []*AccountRegisteredEvent, cursor uint64) *httptest.Server {
		mux := http.NewServeMux()
		mux.HandleFunc("/inbound_registrations", func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"events": events,
				"cursor": cursor,
			})
		})
		return httptest.NewServer(mux)
	}

	s0 := createMockRegServer(honestEvents, 1)
	defer s0.Close()
	s1 := createMockRegServer(honestEvents, 1)
	defer s1.Close()
	s2 := createMockRegServer(honestEvents, 1)
	defer s2.Close()
	s3 := createMockRegServer(dishonestEvents, 5) // 1 lying node
	defer s3.Close()

	qc := NewQuorumClient([]string{s0.URL, s1.URL, s2.URL, s3.URL}, clusterKp.PrivateKey(), clusterKp.PublicKey())
	events, nextCur, err := qc.GetInboundAccountRegistrations(clusterKp.PublicKey(), 0)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), nextCur)
	require.Len(t, events, 1)
	assert.Equal(t, userAddr1, events[0].UserAddress)
}

func TestQuorumClient_AccountRegistrations_DisagreementNoQuorum(t *testing.T) {
	clusterKp := bls.GenerateKeyPair()
	_, userAddr1 := generateECDSAKey()
	_, userAddr2 := generateECDSAKey()

	eventsA := []*AccountRegisteredEvent{
		{Seq: 0, UserAddress: userAddr1, ClusterKey: clusterKp.PublicKey()},
	}
	eventsB := []*AccountRegisteredEvent{
		{Seq: 0, UserAddress: userAddr2, ClusterKey: clusterKp.PublicKey()},
	}

	createMockRegServer := func(events []*AccountRegisteredEvent, cursor uint64) *httptest.Server {
		mux := http.NewServeMux()
		mux.HandleFunc("/inbound_registrations", func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"events": events,
				"cursor": cursor,
			})
		})
		return httptest.NewServer(mux)
	}

	// 4 nodes: 1 says A, 1 says B, 1 says C, 1 says D -> 0 reaches threshold of 2 (f+1)
	s0 := createMockRegServer(eventsA, 1)
	defer s0.Close()
	s1 := createMockRegServer(eventsB, 1)
	defer s1.Close()
	s2 := createMockRegServer(nil, 0)
	defer s2.Close()
	s3 := createMockRegServer(nil, 2)
	defer s3.Close()

	qc := NewQuorumClient([]string{s0.URL, s1.URL, s2.URL, s3.URL}, clusterKp.PrivateKey(), clusterKp.PublicKey())
	events, nextCur, err := qc.GetInboundAccountRegistrations(clusterKp.PublicKey(), 0)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrQuorumNotReached)
	assert.Nil(t, events)
	assert.Equal(t, uint64(0), nextCur, "cursor must NOT advance when quorum is not reached")
}

func TestQuorumClient_AccountRegistrations_MissingNodesNoQuorum(t *testing.T) {
	clusterKp := bls.GenerateKeyPair()
	_, userAddr1 := generateECDSAKey()

	honestEvents := []*AccountRegisteredEvent{
		{Seq: 0, UserAddress: userAddr1, ClusterKey: clusterKp.PublicKey()},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/inbound_registrations", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"events": honestEvents,
			"cursor": 1,
		})
	})
	s0 := httptest.NewServer(mux)
	defer s0.Close()

	// 4 nodes, but 3 are invalid/offline URLs
	qc := NewQuorumClient([]string{s0.URL, "http://127.0.0.1:1", "http://127.0.0.1:2", "http://127.0.0.1:3"}, clusterKp.PrivateKey(), clusterKp.PublicKey())
	events, nextCur, err := qc.GetInboundAccountRegistrations(clusterKp.PublicKey(), 0)
	require.Error(t, err)
	assert.Nil(t, events)
	assert.Equal(t, uint64(0), nextCur, "cursor must NOT advance when responses < threshold")
}

func createMockAccountServer(key cm.PublicKey, found bool) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/account", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"float_identity_key": key[:],
			"found":              found,
		})
	})
	return httptest.NewServer(mux)
}

func TestQuorumClient_GetAccountRegistry_Quorum(t *testing.T) {
	clusterKp := bls.GenerateKeyPair()
	lyingKp := bls.GenerateKeyPair()
	_, userAddr := generateECDSAKey()

	t.Run("4 nodes, 1 lies -> honest majority returned", func(t *testing.T) {
		s0 := createMockAccountServer(clusterKp.PublicKey(), true)
		defer s0.Close()
		s1 := createMockAccountServer(clusterKp.PublicKey(), true)
		defer s1.Close()
		s2 := createMockAccountServer(clusterKp.PublicKey(), true)
		defer s2.Close()
		s3 := createMockAccountServer(lyingKp.PublicKey(), true) // 1 lying node
		defer s3.Close()

		qc := NewQuorumClient([]string{s0.URL, s1.URL, s2.URL, s3.URL}, cm.PrivateKey{}, cm.PublicKey{})
		gotKey, found, err := qc.GetAccountRegistry(userAddr)
		require.NoError(t, err)
		assert.True(t, found)
		assert.Equal(t, clusterKp.PublicKey(), gotKey)
	})

	t.Run("4 nodes, all agree not found -> quorum not found returned", func(t *testing.T) {
		s0 := createMockAccountServer(cm.PublicKey{}, false)
		defer s0.Close()
		s1 := createMockAccountServer(cm.PublicKey{}, false)
		defer s1.Close()
		s2 := createMockAccountServer(cm.PublicKey{}, false)
		defer s2.Close()
		s3 := createMockAccountServer(cm.PublicKey{}, false)
		defer s3.Close()

		qc := NewQuorumClient([]string{s0.URL, s1.URL, s2.URL, s3.URL}, cm.PrivateKey{}, cm.PublicKey{})
		gotKey, found, err := qc.GetAccountRegistry(userAddr)
		require.NoError(t, err)
		assert.False(t, found)
		assert.Equal(t, cm.PublicKey{}, gotKey)
	})

	t.Run("4 nodes, split vote 2 A / 2 B -> ErrQuorumNotReached (no random winner)", func(t *testing.T) {
		kpA := bls.GenerateKeyPair()
		kpB := bls.GenerateKeyPair()
		s0 := createMockAccountServer(kpA.PublicKey(), true)
		defer s0.Close()
		s1 := createMockAccountServer(kpA.PublicKey(), true)
		defer s1.Close()
		s2 := createMockAccountServer(kpB.PublicKey(), true)
		defer s2.Close()
		s3 := createMockAccountServer(kpB.PublicKey(), true)
		defer s3.Close()

		qc := NewQuorumClient([]string{s0.URL, s1.URL, s2.URL, s3.URL}, cm.PrivateKey{}, cm.PublicKey{})
		_, _, err := qc.GetAccountRegistry(userAddr)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrQuorumNotReached)
	})

	t.Run("disagreement or missing nodes -> ErrQuorumNotReached", func(t *testing.T) {
		s0 := createMockAccountServer(clusterKp.PublicKey(), true)
		defer s0.Close()

		qc := NewQuorumClient([]string{s0.URL, "http://127.0.0.1:1", "http://127.0.0.1:2", "http://127.0.0.1:3"}, cm.PrivateKey{}, cm.PublicKey{})
		_, _, err := qc.GetAccountRegistry(userAddr)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrQuorumNotReached)
	})
}

func TestQuorumClient_GetStateRoot_Quorum(t *testing.T) {
	clusterKp := bls.GenerateKeyPair()
	rootA := common.HexToHash("0x1111111111111111111111111111111111111111111111111111111111111111")
	rootB := common.HexToHash("0x2222222222222222222222222222222222222222222222222222222222222222")
	lyingRoot := common.HexToHash("0x9999999999999999999999999999999999999999999999999999999999999999")

	createMockStateRootServer := func(root common.Hash, found bool) *httptest.Server {
		mux := http.NewServeMux()
		mux.HandleFunc("/state_root", func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"root":  root,
				"found": found,
			})
		})
		return httptest.NewServer(mux)
	}

	t.Run("4 nodes, 1 lies -> honest majority returned", func(t *testing.T) {
		s0 := createMockStateRootServer(rootA, true)
		defer s0.Close()
		s1 := createMockStateRootServer(rootA, true)
		defer s1.Close()
		s2 := createMockStateRootServer(rootA, true)
		defer s2.Close()
		s3 := createMockStateRootServer(lyingRoot, true)
		defer s3.Close()

		qc := NewQuorumClient([]string{s0.URL, s1.URL, s2.URL, s3.URL}, cm.PrivateKey{}, cm.PublicKey{})
		gotRoot, found, err := qc.GetStateRoot(clusterKp.PublicKey(), 1)
		require.NoError(t, err)
		assert.True(t, found)
		assert.Equal(t, rootA, gotRoot)
	})

	t.Run("4 nodes, split vote 2 A / 2 B -> ErrQuorumNotReached (no random winner)", func(t *testing.T) {
		s0 := createMockStateRootServer(rootA, true)
		defer s0.Close()
		s1 := createMockStateRootServer(rootA, true)
		defer s1.Close()
		s2 := createMockStateRootServer(rootB, true)
		defer s2.Close()
		s3 := createMockStateRootServer(rootB, true)
		defer s3.Close()

		qc := NewQuorumClient([]string{s0.URL, s1.URL, s2.URL, s3.URL}, cm.PrivateKey{}, cm.PublicKey{})
		_, _, err := qc.GetStateRoot(clusterKp.PublicKey(), 1)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrQuorumNotReached)
	})

	t.Run("4 nodes, all agree not found -> quorum not found returned", func(t *testing.T) {
		s0 := createMockStateRootServer(common.Hash{}, false)
		defer s0.Close()
		s1 := createMockStateRootServer(common.Hash{}, false)
		defer s1.Close()
		s2 := createMockStateRootServer(common.Hash{}, false)
		defer s2.Close()
		s3 := createMockStateRootServer(common.Hash{}, false)
		defer s3.Close()

		qc := NewQuorumClient([]string{s0.URL, s1.URL, s2.URL, s3.URL}, cm.PrivateKey{}, cm.PublicKey{})
		gotRoot, found, err := qc.GetStateRoot(clusterKp.PublicKey(), 1)
		require.NoError(t, err)
		assert.False(t, found)
		assert.Equal(t, common.Hash{}, gotRoot)
	})

	t.Run("disagreement or missing nodes -> ErrQuorumNotReached", func(t *testing.T) {
		s0 := createMockStateRootServer(rootA, true)
		defer s0.Close()

		qc := NewQuorumClient([]string{s0.URL, "http://127.0.0.1:1", "http://127.0.0.1:2", "http://127.0.0.1:3"}, cm.PrivateKey{}, cm.PublicKey{})
		_, _, err := qc.GetStateRoot(clusterKp.PublicKey(), 1)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrQuorumNotReached)
	})
}

func TestQuorumClient_GetLatestBlockCheckpoint_Quorum(t *testing.T) {
	clusterKp := bls.GenerateKeyPair()
	h200 := common.HexToHash("0x200")
	r200 := common.HexToHash("0xa200")
	lyingH := common.HexToHash("0xbad")
	lyingR := common.HexToHash("0xdead")

	createMockLatestServer := func(bn uint64, hash, root common.Hash, found bool) *httptest.Server {
		mux := http.NewServeMux()
		mux.HandleFunc("/block_checkpoint_latest", func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"block_number": bn,
				"block_hash":   hash,
				"state_root":   root,
				"found":        found,
			})
		})
		return httptest.NewServer(mux)
	}

	t.Run("4 nodes, 3 agree, 1 lies -> strong quorum returned", func(t *testing.T) {
		s0 := createMockLatestServer(200, h200, r200, true)
		defer s0.Close()
		s1 := createMockLatestServer(200, h200, r200, true)
		defer s1.Close()
		s2 := createMockLatestServer(200, h200, r200, true)
		defer s2.Close()
		s3 := createMockLatestServer(100, lyingH, lyingR, true)
		defer s3.Close()

		qc := NewQuorumClient([]string{s0.URL, s1.URL, s2.URL, s3.URL}, cm.PrivateKey{}, cm.PublicKey{})
		gotBN, gotHash, gotRoot, found, err := qc.GetLatestBlockCheckpoint(clusterKp.PublicKey())
		require.NoError(t, err)
		assert.True(t, found)
		assert.Equal(t, uint64(200), gotBN)
		assert.Equal(t, h200, gotHash)
		assert.Equal(t, r200, gotRoot)
	})

	t.Run("4 nodes, 3 agree not found -> bootstrap quorum returned", func(t *testing.T) {
		s0 := createMockLatestServer(0, common.Hash{}, common.Hash{}, false)
		defer s0.Close()
		s1 := createMockLatestServer(0, common.Hash{}, common.Hash{}, false)
		defer s1.Close()
		s2 := createMockLatestServer(0, common.Hash{}, common.Hash{}, false)
		defer s2.Close()
		s3 := createMockLatestServer(200, h200, r200, true)
		defer s3.Close()

		qc := NewQuorumClient([]string{s0.URL, s1.URL, s2.URL, s3.URL}, cm.PrivateKey{}, cm.PublicKey{})
		gotBN, _, _, found, err := qc.GetLatestBlockCheckpoint(clusterKp.PublicKey())
		require.NoError(t, err)
		assert.False(t, found)
		assert.Equal(t, uint64(0), gotBN)
	})

	t.Run("4 nodes, split vote 2 vs 2 -> ErrQuorumNotReached", func(t *testing.T) {
		s0 := createMockLatestServer(200, h200, r200, true)
		defer s0.Close()
		s1 := createMockLatestServer(200, h200, r200, true)
		defer s1.Close()
		s2 := createMockLatestServer(100, lyingH, lyingR, true)
		defer s2.Close()
		s3 := createMockLatestServer(100, lyingH, lyingR, true)
		defer s3.Close()

		qc := NewQuorumClient([]string{s0.URL, s1.URL, s2.URL, s3.URL}, cm.PrivateKey{}, cm.PublicKey{})
		_, _, _, _, err := qc.GetLatestBlockCheckpoint(clusterKp.PublicKey())
		assert.ErrorIs(t, err, ErrQuorumNotReached)
	})
}

func TestQuorumClient_ThresholdFormulas(t *testing.T) {
	testCases := []struct {
		n              int
		expectedRead   int // quorumThreshold: f + 1
		expectedStrong int // strongQuorumThreshold: (n+f)/2 + 1
	}{
		{n: 1, expectedRead: 1, expectedStrong: 1},
		{n: 2, expectedRead: 1, expectedStrong: 2},
		{n: 3, expectedRead: 1, expectedStrong: 2},
		{n: 4, expectedRead: 2, expectedStrong: 3},  // canonical 3f+1, f=1: 2f+1=3, N-f=3
		{n: 5, expectedRead: 2, expectedStrong: 4},  // non-canonical: f=1, (5+1)/2+1=4 (prevents 3 A / 3 B equivocation)
		{n: 6, expectedRead: 2, expectedStrong: 4},  // non-canonical: f=1, (6+1)/2+1=4
		{n: 7, expectedRead: 3, expectedStrong: 5},  // canonical 3f+1, f=2: 2f+1=5, N-f=5
		{n: 10, expectedRead: 4, expectedStrong: 7}, // canonical 3f+1, f=3: 2f+1=7, N-f=7
	}
	for _, tc := range testCases {
		urls := make([]string, tc.n)
		for i := 0; i < tc.n; i++ {
			urls[i] = fmt.Sprintf("http://127.0.0.1:%d", 1000+i)
		}
		qc := NewQuorumClient(urls, cm.PrivateKey{}, cm.PublicKey{})
		assert.Equal(t, tc.expectedRead, qc.quorumThreshold(), "read threshold mismatch for n=%d", tc.n)
		assert.Equal(t, tc.expectedStrong, qc.strongQuorumThreshold(), "strong threshold mismatch for n=%d", tc.n)
	}
}

func TestQuorumClient_5Nodes_EquivocationPrevention(t *testing.T) {
	userAddr := common.HexToAddress("0x1111111111111111111111111111111111111111")
	kpA := bls.GenerateKeyPair()
	kpB := bls.GenerateKeyPair()

	// 5 nodes: 3 nodes vote for A, 2 nodes vote for B.
	// In the old algorithm (Q=3), A would win with 3 votes, allowing Byzantine equivocation.
	// With the new formula (Q=4), 3 votes is insufficient, so ErrQuorumNotReached is returned.
	s0 := createMockAccountServer(kpA.PublicKey(), true)
	defer s0.Close()
	s1 := createMockAccountServer(kpA.PublicKey(), true)
	defer s1.Close()
	s2 := createMockAccountServer(kpA.PublicKey(), true)
	defer s2.Close()
	s3 := createMockAccountServer(kpB.PublicKey(), true)
	defer s3.Close()
	s4 := createMockAccountServer(kpB.PublicKey(), true)
	defer s4.Close()

	qc := NewQuorumClient([]string{s0.URL, s1.URL, s2.URL, s3.URL, s4.URL}, cm.PrivateKey{}, cm.PublicKey{})
	assert.Equal(t, 4, qc.strongQuorumThreshold())

	_, _, err := qc.GetAccountRegistry(userAddr)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrQuorumNotReached)

	// If 4 nodes vote for A (exceeding Q=4), A achieves quorum and wins.
	s3Honest := createMockAccountServer(kpA.PublicKey(), true)
	defer s3Honest.Close()
	qcHonest := NewQuorumClient([]string{s0.URL, s1.URL, s2.URL, s3Honest.URL, s4.URL}, cm.PrivateKey{}, cm.PublicKey{})
	gotKey, found, err := qcHonest.GetAccountRegistry(userAddr)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, kpA.PublicKey(), gotKey)
}

func TestQuorumClient_IsConfigured(t *testing.T) {
	kp := bls.GenerateKeyPair()
	var nilQC *QuorumClient
	assert.False(t, nilQC.IsConfigured())

	noNodes := NewQuorumClient(nil, kp.PrivateKey(), kp.PublicKey())
	assert.False(t, noNodes.IsConfigured())

	noKey := NewQuorumClient([]string{"http://127.0.0.1:18601"}, cm.PrivateKey{}, kp.PublicKey())
	assert.False(t, noKey.IsConfigured())

	configured := NewQuorumClient([]string{"http://127.0.0.1:18601"}, kp.PrivateKey(), kp.PublicKey())
	assert.True(t, configured.IsConfigured())
}

func TestQuorumClient_GetReceipt_AllNodesFailReturnsError(t *testing.T) {
	txHash := common.HexToHash("0xdeadbeef")

	// All nodes error (unreachable or HTTP 500) -> returns error so callers can fail fast.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "node error", http.StatusInternalServerError)
	}))
	defer errSrv.Close()

	qcAllFail := NewQuorumClient([]string{errSrv.URL, "http://127.0.0.1:1"}, cm.PrivateKey{}, cm.PublicKey{})
	rcpt, found, err := qcAllFail.GetReceipt(txHash)
	assert.Error(t, err)
	assert.False(t, found)
	assert.Nil(t, rcpt)

	// At least one node responds cleanly with found=false -> returns (nil, false, nil).
	notFoundSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"found": false})
	}))
	defer notFoundSrv.Close()

	qcPartial := NewQuorumClient([]string{errSrv.URL, notFoundSrv.URL}, cm.PrivateKey{}, cm.PublicKey{})
	rcpt, found, err = qcPartial.GetReceipt(txHash)
	assert.NoError(t, err)
	assert.False(t, found)
	assert.Nil(t, rcpt)
}

func TestQuorumClient_ResetNonce_ReReadsCommittedNonce(t *testing.T) {
	kp := bls.GenerateKeyPair()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/nonce" {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"nonce": uint64(5)})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	qc := NewQuorumClient([]string{srv.URL}, kp.PrivateKey(), kp.PublicKey())

	// Simulate an old leader pipeline that had advanced lastSent past the committed chain nonce.
	n1, err := qc.getNextNonce()
	require.NoError(t, err)
	assert.Equal(t, uint64(5), n1)

	n2, err := qc.getNextNonce()
	require.NoError(t, err)
	assert.Equal(t, uint64(6), n2)

	// After ResetNonce() (called when becoming leader again), getNextNonce must re-read 5 from chain.
	qc.ResetNonce()
	nAfter, err := qc.getNextNonce()
	require.NoError(t, err)
	assert.Equal(t, uint64(5), nAfter)
}
