package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	_ "net/http/pprof"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	e_common "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/meta-node-blockchain/meta-node/cmd/simple_chain/processor"
	"github.com/meta-node-blockchain/meta-node/cmd/simple_chain/routes"
	"github.com/meta-node-blockchain/meta-node/pkg/blockchain"
	"github.com/meta-node-blockchain/meta-node/pkg/blockchain/tx_processor"
	"github.com/meta-node-blockchain/meta-node/pkg/bls"
	cm "github.com/meta-node-blockchain/meta-node/pkg/common"
	"github.com/meta-node-blockchain/meta-node/pkg/config"
	"github.com/meta-node-blockchain/meta-node/pkg/explorer"
	"github.com/meta-node-blockchain/meta-node/pkg/filters"
	"github.com/meta-node-blockchain/meta-node/pkg/helppay"
	"github.com/meta-node-blockchain/meta-node/pkg/logger"
	"github.com/meta-node-blockchain/meta-node/pkg/loggerfile"
	"github.com/meta-node-blockchain/meta-node/pkg/metrics"
	"github.com/meta-node-blockchain/meta-node/pkg/mining"
	"github.com/meta-node-blockchain/meta-node/pkg/mvm"
	"github.com/meta-node-blockchain/meta-node/pkg/network"
	"github.com/meta-node-blockchain/meta-node/pkg/node"
	"github.com/meta-node-blockchain/meta-node/pkg/parentchain"
	"github.com/meta-node-blockchain/meta-node/pkg/protocolparams"
	"github.com/meta-node-blockchain/meta-node/pkg/pruning"
	"github.com/meta-node-blockchain/meta-node/pkg/rollup"
	"github.com/meta-node-blockchain/meta-node/pkg/rollup/raftfeed"
	"github.com/meta-node-blockchain/meta-node/pkg/storage"
	"github.com/meta-node-blockchain/meta-node/pkg/tracing"
	"github.com/meta-node-blockchain/meta-node/pkg/transaction"
	"github.com/meta-node-blockchain/meta-node/pkg/transaction_pool"
	"github.com/meta-node-blockchain/meta-node/pkg/transaction_state_db"
	mt_trie "github.com/meta-node-blockchain/meta-node/pkg/trie"
	"github.com/meta-node-blockchain/meta-node/pkg/trie_database"
	"github.com/meta-node-blockchain/meta-node/pkg/utils"
	"github.com/meta-node-blockchain/meta-node/types"
	t_network "github.com/meta-node-blockchain/meta-node/types/network"
)

// FreeFeeAddresses is a list of addresses that can transact without fees
var FreeFeeAddresses = map[e_common.Address]struct{}{}

// rollupInflightKey identifies an in-flight system transaction by payload hash and event type.
type rollupInflightKey struct {
	msgID e_common.Hash
	typ   rollup.EventType
}

// rollupNonceManager manages in-flight system transactions and sequential nonce assignment.
// It deduplicates pending payloads, prunes committed nonces, and provides watchdog stall recovery.
type rollupNonceManager struct {
	mu           sync.Mutex
	inflight     map[rollupInflightKey]uint64
	pendingNonce uint64
	lastDBNonce  uint64
	lastProgress time.Time
}

func newRollupNonceManager() *rollupNonceManager {
	return &rollupNonceManager{
		inflight:     make(map[rollupInflightKey]uint64),
		lastProgress: time.Now(),
	}
}

func (m *rollupNonceManager) Lock() {
	m.mu.Lock()
}

func (m *rollupNonceManager) Unlock() {
	m.mu.Unlock()
}

// PrepareNonce checks if the key is already inflight.
// If already inflight, returns ok=false (should skip proposing).
// If not inflight, cleans up committed nonces (< dbNonce) and returns the allocated nonce with ok=true.
// Must be called with Lock() held.
func (m *rollupNonceManager) PrepareNonce(key rollupInflightKey, dbNonce uint64) (uint64, bool) {
	if dbNonce != m.lastDBNonce {
		m.lastDBNonce = dbNonce
		m.lastProgress = time.Now()
	}
	for k, n := range m.inflight {
		if n < dbNonce {
			delete(m.inflight, k)
		}
	}
	if len(m.inflight) > 0 && time.Since(m.lastProgress) > 60*time.Second {
		m.inflight = make(map[rollupInflightKey]uint64)
		m.lastProgress = time.Now()
	}
	if _, pending := m.inflight[key]; pending {
		return 0, false
	}
	if len(m.inflight) == 0 || m.pendingNonce < dbNonce {
		m.pendingNonce = dbNonce
	}
	return m.pendingNonce, true
}

// OnSuccess records the transaction as in-flight and advances pendingNonce.
// Must be called with Lock() held.
func (m *rollupNonceManager) OnSuccess(key rollupInflightKey, assignedNonce uint64) {
	m.inflight[key] = assignedNonce
	if m.pendingNonce <= assignedNonce {
		m.pendingNonce = assignedNonce + 1
	}
}

// OnFailure syncs state after a pool addition failure without dropping other valid in-flight transactions.
// Must be called with Lock() held.
func (m *rollupNonceManager) OnFailure(freshDBNonce uint64) {
	if freshDBNonce != m.lastDBNonce {
		m.lastDBNonce = freshDBNonce
		m.lastProgress = time.Now()
	}
	for k, n := range m.inflight {
		if n < freshDBNonce {
			delete(m.inflight, k)
		}
	}
	if m.pendingNonce < freshDBNonce {
		m.pendingNonce = freshDBNonce
	}
}

// App defines the main application structure
type App struct {
	// Configuration
	config                 *config.SimpleChainConfig
	genesis                *config.GenesisData
	protocolReport         protocolparams.Report // fingerprint of the consensus-relevant settings, computed once at startup
	keyPair                *bls.KeyPair
	chainState             *blockchain.ChainState
	explorerSearch         *explorer.ExplorerSearchService
	miningService          *mining.MiningService
	explorerReadOnlySearch *explorer.ExplorerSearchService

	// Network components
	node               *node.HostNode
	connectionsManager t_network.ConnectionsManager
	messageSender      t_network.MessageSender
	socketServer       t_network.SocketServer

	// Storage components
	storageManager     *storage.StorageManager
	transactionStateDB *transaction_state_db.TransactionStateDB
	// Transaction handling
	transactionPool *transaction_pool.TransactionPool
	startLastBlock  types.Block

	// Event system
	eventSystem *filters.EventSystem

	// Processors
	connectionProcessor  *processor.ConnectionProcessor
	stateProcessor       *processor.StateProcessor
	transactionProcessor *processor.TransactionProcessor
	blockProcessor       *processor.BlockProcessor
	subscribeProcessor   *processor.SubscribeProcessor

	// Lifecycle management
	ctx    context.Context
	cancel context.CancelFunc

	// Performance monitoring
	handler          *network.Handler
	metricsCollector *MetricsCollector

	// Pruning
	pruningManager *pruning.PruningManager

	// Rollup Components
	rollupStore            rollup.Store
	crossNodeHandler       *rollup.CrossNodeHandler
	accountRegistryHandler *rollup.AccountRegistryHandler
	sendWorker             *rollup.SendWorker
	recvWorker             *rollup.ReceiveWorker
	reclaimWorker          *rollup.ReclaimWorker
	regWorker              *rollup.RegistrationWorker
	regRelay               *rollup.RegistrationRelay
	regTracker             *processor.RegistrationTracker
	checkpointWorker       *rollup.CheckpointWorker
	parentClient           parentchain.Client
	rollupEnabled          bool // true only when PARENT_CHAIN_URL is set: rollup workers + parent-chain registration

	// conservation checks that the cluster's BLS float on the Parent Chain equals the sum of the cluster's accounts and
	// gates new outbound cross-chain transfers (BLS_CONSERVATION_MODE=enforce|warn|off, default enforce).
	conservation     *rollup.ConservationGuard
	conservationRun  func() // starts the periodic measurement
	conservationStop chan struct{}

	// Committee key health status
	committeeKeyStatusMu sync.RWMutex
	committeeKeyStatus   string // "ok", "mismatch", "not_validator", "unknown"
	committeeKeyWarn     string

	// HelpPay sponsor wallet manager
	helpPayManager *helppay.Manager
}

// CommitteeKeyStatus returns the current validator committee key status ("ok", "mismatch", "not_validator", "unknown") and any warning message.
func (app *App) CommitteeKeyStatus() (string, string) {
	app.committeeKeyStatusMu.RLock()
	defer app.committeeKeyStatusMu.RUnlock()
	status := app.committeeKeyStatus
	if status == "" {
		status = "unknown"
	}
	return status, app.committeeKeyWarn
}

func (app *App) setCommitteeKeyStatus(status, warn string) {
	app.committeeKeyStatusMu.Lock()
	defer app.committeeKeyStatusMu.Unlock()
	app.committeeKeyStatus = status
	app.committeeKeyWarn = warn
}

// NewApp creates and initializes a new blockchain application
func NewApp(configFilePath string, logLevel int) (*App, error) {

	logger.SetConfig(&logger.LoggerConfig{
		Flag:    logLevel,
		Outputs: []*os.File{os.Stdout},
	})

	storage.InitIncrementingCounterFromBootTime()
	// Initialize basic structure and lifecycle context
	app := &App{}
	app.ctx, app.cancel = context.WithCancel(context.Background())

	// Load configuration
	var err error
	app.config, err = config.LoadConfig(configFilePath)
	if err != nil {
		return nil, fmt.Errorf("failed to load config: %v", err)
	}
	if err := raftfeed.ValidateConfig(app.config); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}

	// Issue #103 / P0-2: Enforce that SKIP_MEMPOOL_SIG_VERIFY is fail-closed.
	// Bypassing mempool signature verification is ONLY allowed if explicitly enabled
	// for development/benchmarks (METANODE_DEVNET=true) on non-production chains.
	// It is strictly forbidden on production chain (ChainId == 991) or production environments.
	if os.Getenv("SKIP_MEMPOOL_SIG_VERIFY") == "true" {
		isExplicitDev := os.Getenv("METANODE_DEVNET") == "true"
		isProduction := os.Getenv("NODE_ENV") == "production" ||
			os.Getenv("ENVIRONMENT") == "production" ||
			os.Getenv("METANODE_ENV") == "production" ||
			(app.config.ChainId != nil && app.config.ChainId.Cmp(big.NewInt(991)) == 0)

		if !isExplicitDev || isProduction {
			return nil, fmt.Errorf("FATAL SECURITY VIOLATION (Issue #103): SKIP_MEMPOOL_SIG_VERIFY=true is strictly forbidden on production chain (Chain ID 991) or without explicit METANODE_DEVNET=true")
		}
		isPrivacy := app.config.PrivacyMode || os.Getenv("PRIVACY_MODE") == "true"
		if strings.ToLower(app.config.ConsensusMode) == "raft" || isPrivacy {
			return nil, fmt.Errorf("FATAL SECURITY VIOLATION (Issue #103): SKIP_MEMPOOL_SIG_VERIFY=true is strictly forbidden when consensus_mode is 'raft' or privacy_mode is true")
		}
		logger.Warn("⚠️ [SECURITY WARNING] SKIP_MEMPOOL_SIG_VERIFY=true: Transaction signature verification is BYPASSED (explicit devnet benchmark mode)!")
	}

	cacheEnabled := false
	if app.config.MVMCacheEnabled != nil {
		cacheEnabled = *app.config.MVMCacheEnabled
	}
	logger.Info("🔧 [MVM CACHE] C++ MVM account state caching enabled: %v", cacheEnabled)

	// Configure Xapian base path — combine RootPath + Databases.XapianPath, same pattern as other DBs.
	// e.g. RootPath="./sample/node0/data-write/data" + XapianPath="/xapian"
	//   → fullXapianPath = "./sample/node0/data-write/data/xapian"
	// Falls back to RootPath+"/xapian" if XapianPath not set.
	{
		xapianRelPath := config.PathXapian
		fullXapianPath := config.JoinPathIfNotURL(app.config.Databases.RootPath, xapianRelPath)
		if mkErr := os.MkdirAll(fullXapianPath, 0755); mkErr != nil {
			return nil, fmt.Errorf(
				"[STARTUP FATAL] cannot create xapian path %q (RootPath=%q, XapianPath=%q): %w\n"+
					"  → Check: path permissions, disk space, parent directory exists",
				fullXapianPath, app.config.Databases.RootPath, xapianRelPath, mkErr,
			)
		}
		mvm.ConfigureXapianBasePath(fullXapianPath)
	}

	// Set state trie backend from config (must be before any trie creation)
	mt_trie.SetStateBackend(app.config.StateBackend)

	// Set EVM execution mode from config (must be before any transaction
	// processing). See note/tee_dual_mode_execution_plan.md.
	mvm.SetExecutionMode(app.config.ExecutionMode)

	// Initialize NOMT database if backend is "nomt" (must be before any NewStateTrie calls)
	if mt_trie.GetStateBackend() == mt_trie.BackendNOMT {
		nomtPath := config.JoinPathIfNotURL(app.config.Databases.RootPath, "/consensus/nomt_db")
		// Apply config with sensible defaults
		commitConcurrency := app.config.NomtCommitConcurrency
		if commitConcurrency <= 0 {
			commitConcurrency = 4
		}
		pageCacheMB := app.config.NomtPageCacheMB
		if pageCacheMB <= 0 {
			pageCacheMB = utils.ActiveResourceDefaults().NomtPageCacheMB
		}
		leafCacheMB := app.config.NomtLeafCacheMB
		if leafCacheMB <= 0 {
			leafCacheMB = utils.ActiveResourceDefaults().NomtLeafCacheMB
		}
		if err := mt_trie.InitNomtDB(nomtPath, commitConcurrency, pageCacheMB, leafCacheMB); err != nil {
			return nil, fmt.Errorf("failed to initialize NOMT database: %v", err)
		}
	}

	app.storageManager = storage.NewStorageManager()

	// Set shared Pebble block cache and memtable sizes BEFORE any DB (including backupDB) opens
	if err := app.initBackupDB(); err != nil {
		return nil, err
	}

	// Initialize network components
	if err := app.initNetwork(); err != nil {
		return nil, fmt.Errorf("failed to initialize network: %v", err)
	}

	// Initialize storage
	if err := app.initStorage(); err != nil {
		return nil, fmt.Errorf("failed to initialize storage: %v", err)
	}

	// Initialize blockchain components
	if err := app.initBlockchain(); err != nil {
		return nil, fmt.Errorf("failed to initialize blockchain: %v", err)
	}

	// CRITICAL: Mark blockchain initialization as complete. This flag is read by
	// HandleGetLastBlockNumberRequest to determine is_ready=true. It must ONLY be
	// set AFTER initBlockchain() has fully loaded and verified the chain state
	// (including LevelDB → metadata consistency checks).
	storage.SetBlockchainInitDone()

	if err := app.initExplorer(); err != nil {
		return nil, err
	}

	// Initialize Rollup Components
	// The rollup workers and the parent-chain registration only make sense on a node that has a parent chain.
	// A plain simple-chain node (Rust consensus, no parent chain) must not poll a non-existent endpoint, so they
	// are enabled only when PARENT_CHAIN_URL is set explicitly. The client is still built (default URL) so RPC
	// handlers that reference it never see a nil pointer.
	parentChainURL := os.Getenv("PARENT_CHAIN_URL")
	parentChainURLs := os.Getenv("PARENT_CHAIN_URLS")
	var urls []string
	if parentChainURLs != "" {
		for _, u := range strings.Split(parentChainURLs, ",") {
			u = strings.TrimSpace(u)
			if u != "" {
				urls = append(urls, u)
			}
		}
	} else if parentChainURL != "" {
		for _, u := range strings.Split(parentChainURL, ",") {
			u = strings.TrimSpace(u)
			if u != "" {
				urls = append(urls, u)
			}
		}
	}

	app.rollupEnabled = len(urls) > 0
	if !app.rollupEnabled {
		urls = []string{"http://127.0.0.1:8547"}
		logger.Info("PARENT_CHAIN_URL / PARENT_CHAIN_URLS is not set: rollup workers and parent-chain registration are disabled")
	}
	parentClient := parentchain.NewQuorumClient(urls, app.keyPair.PrivateKey(), app.keyPair.PublicKey())
	app.parentClient = parentClient

	if app.rollupEnabled {
		if err := verifyParentChainID(parentClient, parentchain.ParentChainID); err != nil {
			return nil, err
		}
	}

	scAdapter := &smartContractDBAdapter{chainState: app.chainState}
	rollupStore := rollup.NewDBStore(scAdapter)
	app.rollupStore = rollupStore

	// Register account on Parent Chain for this Exec Node (only if not yet registered; in Raft mode run once on leader).
	registerDigest := parentchain.ComputeRegisterAccountMessage(app.keyPair.Address(), app.keyPair.PublicKey())
	clusterSig := bls.Sign(app.keyPair.PrivateKey(), registerDigest)

	stateDBAdapter := &accountStateDBAdapter{chainState: app.chainState}
	clusterID := uint64(1) // Default to 1
	if app.config.ClusterId != nil {
		clusterID = app.config.ClusterId.Uint64()
	} else if app.config.ClusterIdCamel != nil {
		clusterID = app.config.ClusterIdCamel.Uint64()
	} else if app.config.ChainId != nil {
		clusterID = app.config.ChainId.Uint64()
	}

	registrar := &nodeSelfRegistrar{}
	raftMode := app.config.ConsensusMode == "raft" && app.config.Raft != nil
	if app.rollupEnabled && !raftMode {
		registrar.ensure(parentClient, app.keyPair.Address(), app.keyPair.PublicKey(), clusterSig, clusterID)
	}

	app.crossNodeHandler = rollup.NewCrossNodeHandler(app.keyPair.PublicKey())
	app.accountRegistryHandler = rollup.NewAccountRegistryHandler(app.keyPair.PublicKey())
	if app.config.ChainId != nil && app.config.ChainId.IsUint64() && app.config.ChainId.Sign() > 0 {
		app.accountRegistryHandler.SetChainID(app.config.ChainId.Uint64())
	}
	app.sendWorker = rollup.NewSendWorker(rollupStore, parentClient, app.keyPair, app.keyPair.PublicKey(), clusterID)
	app.recvWorker = rollup.NewReceiveWorker(rollupStore, stateDBAdapter, parentClient, app.keyPair)
	app.reclaimWorker = rollup.NewReclaimWorker(rollupStore, stateDBAdapter, parentClient, app.keyPair)
	app.regWorker = rollup.NewRegistrationWorker(stateDBAdapter, parentClient, app.keyPair, app.keyPair.PublicKey())
	if app.config.Raft != nil && app.rollupEnabled {
		interval := app.config.Raft.GetCheckpointIntervalBlocks()
		if interval > 0 {
			srcAdapter := &raftCheckpointSourceAdapter{}
			app.checkpointWorker = rollup.NewCheckpointWorker(parentClient, srcAdapter, app.keyPair, interval, 2*time.Second)
		}
	}
	// Users register ONLY with this node (mtn_registerAccount); the relay forwards the cluster-signed registration to the
	// Parent Chain automatically and tracks the outcome. Same key the node already uses to self-register on the parent.
	app.regRelay = rollup.NewRegistrationRelay(parentClient, app.keyPair.PublicKey(),
		func(digest []byte) cm.Sign { return bls.Sign(app.keyPair.PrivateKey(), digest) },
		stateDBAdapter.GetParentRegistered)
	// PARENT_REGISTRATION_BATCH_SIZE > 1 sends registrations in batch transactions (one parent nonce per batch). Off by
	// default: enable only after EVERY Parent Chain node runs a version with METHOD_REGISTER_ACCOUNTS_BATCH.
	if v := os.Getenv("PARENT_REGISTRATION_BATCH_SIZE"); v != "" {
		if n, err := strconv.Atoi(v); err != nil || n < 0 {
			logger.Warn("Ignoring invalid PARENT_REGISTRATION_BATCH_SIZE=%q (want an integer; 0 or 1 disables batching)", v)
		} else if n > 1 {
			app.regRelay.SetBatchSize(n)
			logger.Info("Registration relay: batching up to %d registrations per Parent Chain transaction", n)
		}
	}
	app.regRelay.SetProvisionalChecker(stateDBAdapter.GetProvisional)
	app.regRelay.SetLockedChecker(stateDBAdapter.GetLocked)
	app.regRelay.SetLockedHomeClusterChecker(stateDBAdapter.GetLockedHomeCluster)
	if app.storageManager != nil && app.storageManager.GetStorageMapping() != nil {
		store := rollup.NewKVRelayStore(durableKV{app.storageManager.GetStorageMapping()})
		if err := app.regRelay.SetStore(store); err != nil {
			logger.Warn("Failed to initialize durable storage for registration relay: %v", err)
		}
	}
	app.regTracker = processor.NewRegistrationTracker()
	if app.regRelay != nil {
		app.regRelay.SetOnStatusChanged(app.regTracker.PushResult)
		if raftMode {
			app.regRelay.SetLeaderChecker(raftfeed.IsLeader)
			app.regRelay.SetLeaderForwarder(func(user e_common.Address, userSig []byte) error {
				_, err := raftfeed.ForwardRegisterAccount(user, userSig)
				return err
			})
			raftfeed.SetRegistrationHandler(&registrationRelayAdapter{relay: app.regRelay})
		}
	}
	if raftMode {
		raftfeed.SetAlertSink(func(msg string) {
			logger.Telegram(msg)
		})
		nodeAddr := app.keyPair.Address()
		nodePub := app.keyPair.PublicKey()
		rollupOn := app.rollupEnabled
		raftfeed.SetOnBecomeLeader(func() {
			parentClient.ResetNonce()
			if rollupOn {
				registrar.ensure(parentClient, nodeAddr, nodePub, clusterSig, clusterID)
				// If ensure did not complete (transient Parent outage), retry periodically while
				// still leader. Max 5 retries with 30s intervals; a future leadership transition
				// will also re-trigger ensure() from scratch via SetOnBecomeLeader.
				go func() {
					const maxRetries = 5
					ticker := time.NewTicker(30 * time.Second)
					defer ticker.Stop()
					for i := 0; i < maxRetries; i++ {
						<-ticker.C
						if !raftfeed.IsLeader() {
							return
						}
						if registrar.done() {
							return
						}
						registrar.ensure(parentClient, nodeAddr, nodePub, clusterSig, clusterID)
					}
				}()
			}
		})
	}

	// Conservation: the cluster's BLS identity represents all of its accounts, so its float on the Parent Chain must
	// always equal the sum of the accounts (plus what is demonstrably in flight). Until that is verified, and while a
	// violation is confirmed, no new value may leave the cluster.
	consMode := rollup.ConservationOff
	if app.rollupEnabled {
		m, modeErr := rollup.ParseConservationMode(os.Getenv("BLS_CONSERVATION_MODE"))
		if modeErr != nil {
			return nil, modeErr
		}
		consMode = m
	}
	app.conservation = rollup.NewConservationGuard(consMode)
	app.conservationStop = make(chan struct{})
	app.sendWorker.Gate = app.conservation.Allow
	consInterval := 300 * time.Second
	if v, convErr := strconv.Atoi(os.Getenv("BLS_CONSERVATION_INTERVAL_SECONDS")); convErr == nil && v > 0 {
		consInterval = time.Duration(v) * time.Second
	}
	consInputs := rollup.ConservationInputs{
		Store:       rollupStore,
		Client:      parentClient,
		Float:       parentClient,
		BLS:         app.keyPair.PublicKey(),
		TotalSupply: stateDBAdapter.TotalSupply,
		RecvCursor:  app.recvWorker.Cursor,
	}
	app.conservationRun = func() { app.conservation.Run(consInputs, consInterval, app.conservationStop) }
	gateEnabled := app.config != nil && app.config.AccountGateParentRegistered()
	tx_processor.InitParentChainGatewayHandlerWithGate(crossChainTransferDispatcherAdapter{
		h:          app.crossNodeHandler,
		sendWorker: app.sendWorker,
	}, gateEnabled)
	if h := tx_processor.GetParentChainGatewayHandler(); h != nil {
		h.SetAccountGate(gateEnabled)
	}

	rollupNonceMgr := newRollupNonceManager()

	// Attestations are signed with this validator's committee key (Databases.BLSPrivateKey, the key whose public half is
	// the validator account's PublicKeyBls); single-key deployments fall back to the node key.
	attestKey := app.keyPair
	if hexKey := app.config.Databases.BLSPrivateKey; hexKey != "" {
		if priv, _, _ := bls.GenerateKeyPairFromSecretKey(hexKey); len(priv.Bytes()) > 0 {
			attestKey = bls.NewKeyPair(priv.Bytes())
		} else {
			logger.Warn("Invalid Databases.BLSPrivateKey: registration attestations fall back to the node key")
		}
	}
	app.regWorker.SetAttestationKey(attestKey)
	if app.accountRegistryHandler != nil {
		trustedKeys := []cm.PublicKey{app.keyPair.PublicKey()}
		if attestKey != nil && attestKey.PublicKey() != app.keyPair.PublicKey() {
			trustedKeys = append(trustedKeys, attestKey.PublicKey())
		}
		app.accountRegistryHandler.SetTrustedValidators(trustedKeys)
	}

	cfgAddr := e_common.HexToAddress(app.config.Address)
	attestPub := attestKey.PublicKey()
	if isVal, warn := tx_processor.VerifyNodeCommitteeKey(app.chainState, app.keyPair.Address(), cfgAddr, attestPub); isVal {
		if warn != "" {
			metrics.ValidatorCommitteeKeyValid.Set(0)
			app.setCommitteeKeyStatus("mismatch", warn)
			logger.Error("❌ [COMMITTEE-KEY-MISMATCH] %s", warn)
		} else {
			metrics.ValidatorCommitteeKeyValid.Set(1)
			app.setCommitteeKeyStatus("ok", "")
			logger.Info("✅ [COMMITTEE-KEY-OK] Validator attestation key %x verified in active committee", attestPub[:6])
		}
	} else {
		metrics.ValidatorCommitteeKeyValid.Set(-1)
		app.setCommitteeKeyStatus("not_validator", "")
		logger.Info("ℹ️ [COMMITTEE-KEY-INFO] Node address %s is not in the validator committee (non-validator/RPC node)", app.keyPair.Address().Hex())
	}
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			// Point lookups only (never GetAllValidators from a timer goroutine: it races the block commit).
			isVal, warn, err := tx_processor.VerifyNodeCommitteeKeyLight(app.chainState, app.keyPair.Address(), cfgAddr, attestPub)
			switch {
			case err != nil:
				logger.Warn("[COMMITTEE-KEY-PERIODIC-CHECK] state read failed, keeping previous status: %v", err)
			case isVal && warn != "":
				metrics.ValidatorCommitteeKeyValid.Set(0)
				app.setCommitteeKeyStatus("mismatch", warn)
				logger.Error("❌ [COMMITTEE-KEY-PERIODIC-CHECK] %s", warn)
			case isVal:
				metrics.ValidatorCommitteeKeyValid.Set(1)
				app.setCommitteeKeyStatus("ok", "")
			default:
				metrics.ValidatorCommitteeKeyValid.Set(-1)
				app.setCommitteeKeyStatus("not_validator", "")
			}
			if app.regRelay != nil {
				cnt, maxAge := app.regRelay.PendingStats()
				metrics.AccountRegistrationPendingTotal.Set(float64(cnt))
				metrics.AccountRegistrationPendingMaxAgeSeconds.Set(maxAge)
			}
		}
	}()

	eventProposer := func(event rollup.Event, msgID e_common.Hash, sourceSeq uint64, sourcePubKey cm.PublicKey, destPubKey cm.PublicKey, payloadHash e_common.Hash) error {
		rollupNonceMgr.Lock()
		defer rollupNonceMgr.Unlock()

		state, err := app.chainState.GetAccountStateDB().AccountState(attestKey.Address())
		var dbNonce uint64
		if err == nil && state != nil {
			dbNonce = state.Nonce()
		}
		// Nonce allocation for system txs. TransactionPool keys on (sender, nonce), so two
		// events proposed with the same nonce collide ("already exists in pool") no matter what
		// their payloads are. Two failure modes to avoid at once:
		//  (a) ReceiveWorker/ReclaimWorker re-propose a still-non-terminal record's event every
		//      5s tick until its state changes, so blindly taking a fresh nonce per call drifts
		//      far ahead of the on-chain nonce (seen live: 38 vs 1) and strands the tx that
		//      would actually be accepted next;
		//  (b) unconditionally resetting to the on-chain nonce (the earlier fix for (a)) makes
		//      every event in the SAME tick read the same not-yet-committed nonce, so only the
		//      first lands per tick (seen live with 10 concurrent transfers: 2/10 credited).
		// Fix: remember which (msgID, event type) already holds a nonce that hasn't been
		// consumed on-chain yet and don't resubmit it; hand new events consecutive nonces after
		// the highest one outstanding. Entries whose nonce the chain has passed are dropped, so
		// an event that executed but left its record unchanged is simply re-proposed later.
		// The stall reset below is proposer-local retry hygiene only (no consensus decision
		// depends on it): if the on-chain nonce makes no progress while events are in flight
		// (e.g. a tx was dropped from the pool), forget them and start again from dbNonce.
		inflightKey := rollupInflightKey{msgID: msgID, typ: event.Type}
		assignedNonce, ok := rollupNonceMgr.PrepareNonce(inflightKey, dbNonce)
		if !ok {
			return nil
		}

		payload := rollup.RollupSystemPayload{
			Event:        event,
			MsgID:        msgID,
			SourceSeq:    sourceSeq,
			SourcePubKey: sourcePubKey,
			DestPubKey:   destPubKey,
			PayloadHash:  payloadHash,
		}
		innerData, err := rollup.MarshalRollupSystemPayload(&payload)
		if err != nil {
			logger.Error("failed to marshal RollupSystemPayload: %v", err)
			return err
		}
		chainID := app.config.ChainId.Uint64()

		// Skip if already attested on chain by this node or already applied (tombstone)
		if rollup.HasPendingRollupSystemAttestation(&smartContractDBAdapter{chainState: app.chainState}, chainID, innerData, attestKey.PublicKey()) {
			return nil
		}

		digest := rollup.ComputeRollupSystemEventDigest(chainID, innerData)
		sig := bls.Sign(attestKey.PrivateKey(), digest)
		attested := rollup.RollupSystemAttestedPayload{
			Kind:  rollup.PayloadKindRollupSystemAttested,
			Inner: innerData,
			Attestations: []rollup.RegistrationAttestation{
				{
					ValidatorPubkey: attestKey.PublicKey(),
					Signature:       sig,
				},
			},
		}
		eventData, err := rollup.MarshalRollupSystemAttestedPayload(&attested)
		if err != nil {
			logger.Error("failed to marshal RollupSystemAttestedPayload: %v", err)
			return err
		}

		tx := transaction.NewTransaction(
			attestKey.Address(),
			rollup.RollupSystemAddress,
			big.NewInt(0),
			21000,
			1_000_000_000, // maxGasPrice: only the FIRST system tx from this address (nonce 0)
			// is fee-exempt (validation.go's "tx.GetNonce() == 0 { isFree = true }" rule) --
			// every later one (e.g. the EventClaimedConfirmed leg) is a normal fee-paying tx and
			// must clear common.MINIMUM_BASE_FEE (100000); found live with maxGasPrice=0:
			// "invalid max gas price, expected at least 100000" on the second system tx. The
			// self_alloc balance run_devnet.sh's build_genesis gives this address is large
			// enough to cover this indefinitely.
			0, // maxTimeUse
			eventData,
			nil,             // relatedAddresses
			e_common.Hash{}, // lastDeviceKey
			e_common.Hash{}, // newDeviceKey
			assignedNonce,
			app.config.ChainId.Uint64(), // chainID: must match the real configured chain, not a
			// hardcoded literal -- found live: hardcoded 1 was rejected with "invalid chain id"
			// on this devnet, whose real ChainId is 991 (0x3df).
		)
		tx.SetSign(attestKey.PrivateKey())

		// Must go through TxValidatorPool (app.transactionProcessor's embedded pool), NOT
		// app.transactionPool.AddTransaction(). app.transactionPool (pkg/transaction_pool) is
		// only ever read for load-monitoring (CountTransactions() in processors.go's
		// startSystemLoadMonitor) -- it is never drained by the Rust consensus leader when
		// packing a block. TxValidatorPool is the pool every real RPC-submitted tx actually
		// goes through (see rpc_transaction.go's sendRawEthTransactionSync ->
		// ProcessTransactionFromRpc -> tp.AddTransactionToPool, an embedded-field-promoted
		// TxValidatorPool method). Found live: a system event tx added via the old
		// app.transactionPool.AddTransaction() sat forever with the sender's on-chain nonce
		// never advancing (confirmed via eth_getTransactionCount staying 0 for 10+ minutes
		// while Rust consensus rounds and DAG commits kept advancing normally) -- it was
		// accepted into a pool nothing ever reads from, so it was silently never dispatched to
		// RollupSystemHandler at all.
		_, err = app.transactionProcessor.AddTransactionToPool(tx)
		if err != nil {
			if freshState, sErr := app.chainState.GetAccountStateDB().AccountState(attestKey.Address()); sErr == nil && freshState != nil {
				rollupNonceMgr.OnFailure(freshState.Nonce())
			}
			return err
		}
		rollupNonceMgr.OnSuccess(inflightKey, assignedNonce)
		logger.Info("📡 [ROLLUP-PROPOSER] Proposed Event %T to Raft Tx Pool (Nonce %d)", event, tx.GetNonce())
		return nil
	}

	app.sendWorker.EventProposer = eventProposer
	app.recvWorker.EventProposer = eventProposer
	app.reclaimWorker.EventProposer = eventProposer
	app.regWorker.AlreadyAttested = func(user e_common.Address, parentSeq uint64) bool {
		return rollup.HasPendingAttestation(&smartContractDBAdapter{chainState: app.chainState},
			parentchain.ParentChainID, user, app.keyPair.PublicKey(), parentSeq, attestKey.PublicKey())
	}
	proposeRegPayload := func(payload []byte, kind string) error {
		rollupNonceMgr.Lock()
		defer rollupNonceMgr.Unlock()

		state, err := app.chainState.GetAccountStateDB().AccountState(attestKey.Address())
		var dbNonce uint64
		if err == nil && state != nil {
			dbNonce = state.Nonce()
		}
		payloadHash := e_common.BytesToHash(crypto.Keccak256(payload))
		inflightKey := rollupInflightKey{msgID: payloadHash, typ: rollup.EventType(kind)}
		assignedNonce, ok := rollupNonceMgr.PrepareNonce(inflightKey, dbNonce)
		if !ok {
			return nil
		}

		tx := transaction.NewTransaction(
			attestKey.Address(),
			rollup.RollupSystemAddress,
			big.NewInt(0),
			21000,
			1_000_000_000,
			0,
			payload,
			nil,
			e_common.Hash{},
			e_common.Hash{},
			assignedNonce,
			app.config.ChainId.Uint64(),
		)
		tx.SetSign(attestKey.PrivateKey())

		_, err = app.transactionProcessor.AddTransactionToPool(tx)
		if err != nil {
			if freshState, sErr := app.chainState.GetAccountStateDB().AccountState(attestKey.Address()); sErr == nil && freshState != nil {
				rollupNonceMgr.OnFailure(freshState.Nonce())
			}
			return err
		}
		rollupNonceMgr.OnSuccess(inflightKey, assignedNonce)
		logger.Info("📡 [REGISTRATION-PROPOSER] Proposed %s event to Tx Pool (Nonce %d)", kind, tx.GetNonce())
		return nil
	}

	app.regWorker.EventProposer = func(payload []byte) error {
		return proposeRegPayload(payload, rollup.SystemPayloadKindAccountRegistered)
	}

	if app.rollupEnabled {
		app.regRelay.SetProvisionalProposer(func(user e_common.Address, userSig []byte) error {
			payload := rollup.AccountRegistrationPayload{
				Kind:       rollup.SystemPayloadKindAccountProvisional,
				User:       user,
				ClusterKey: app.keyPair.PublicKey(),
				UserSig:    userSig,
			}
			if ak := attestKey; ak != nil {
				chainID := app.config.ChainId.Uint64()
				if app.accountRegistryHandler != nil {
					chainID = app.accountRegistryHandler.AttestChainID()
				}
				digest := rollup.ComputeAccountProvisionalAttestDigest(chainID, user, app.keyPair.PublicKey(), userSig)
				payload.Attestations = []rollup.RegistrationAttestation{{
					ValidatorPubkey: ak.PublicKey(),
					Signature:       bls.Sign(ak.PrivateKey(), digest),
				}}
			}
			data, err := payload.MarshalProto()
			if err != nil {
				return err
			}
			return proposeRegPayload(data, rollup.SystemPayloadKindAccountProvisional)
		})

		app.regRelay.SetLockProposer(func(user e_common.Address, homeCluster cm.PublicKey) error {
			payload := rollup.AccountRegistrationPayload{
				Kind:        rollup.SystemPayloadKindAccountLocked,
				User:        user,
				HomeCluster: homeCluster,
			}
			// Same signer preference as the other proposers (attestKey falls back to app.keyPair when no separate
			// committee key is configured), so verifyAttestations sees the key registered in the committee.
			signer := attestKey
			if signer == nil {
				signer = app.keyPair
			}
			if signer != nil {
				chainID := app.config.ChainId.Uint64()
				if app.accountRegistryHandler != nil {
					chainID = app.accountRegistryHandler.AttestChainID()
				}
				digest := rollup.ComputeAccountLockedAttestDigest(chainID, user, homeCluster, 0)
				payload.Attestations = []rollup.RegistrationAttestation{{
					ValidatorPubkey: signer.PublicKey(),
					Signature:       bls.Sign(signer.PrivateKey(), digest),
				}}
			}
			data, err := payload.MarshalProto()
			if err != nil {
				return err
			}
			return proposeRegPayload(data, rollup.SystemPayloadKindAccountLocked)
		})

		app.regRelay.SetLockAlreadyAttested(func(user e_common.Address, homeCluster cm.PublicKey) bool {
			signer := attestKey
			if signer == nil {
				signer = app.keyPair
			}
			if signer == nil {
				return false
			}
			chainID := app.config.ChainId.Uint64()
			if app.accountRegistryHandler != nil {
				chainID = app.accountRegistryHandler.AttestChainID()
			}
			return rollup.HasPendingLockAttestation(&smartContractDBAdapter{chainState: app.chainState},
				chainID, user, homeCluster, signer.PublicKey())
		})

		if app.accountRegistryHandler != nil && app.config.AccountGateParentRegistered() {
			app.accountRegistryHandler.OnProvisionalApplied = app.regRelay.EnqueueWatch
			// A tx->block mapping is written only by the block commit (after the executed state is adopted), so it
			// tells a watcher that an account_provisional tx is committed and an absent flag is final.
			app.regRelay.SetTxCommittedChecker(func(txHash e_common.Hash) bool {
				bc := blockchain.GetBlockChainInstance()
				if bc == nil {
					return false
				}
				_, ok := bc.GetBlockNumberByTxHashFast(txHash)
				return ok
			})
		}
	}

	if app.config.IsMining {
		// 1. Khởi tạo EthTransactionBroadcaster
		ethBroadcaster, err := NewEthTransactionBroadcaster(config.ConfigApp.ClientRpcUrl)
		if err != nil {
			logger.Error("Failed to initialize Ethereum transaction broadcaster: %v", err)
			os.Exit(1)
		}

		dbPath := app.config.MiningDbPath
		miningService, err := mining.NewMiningService(dbPath, config.ConfigApp.RewardSenderPrivateKey,
			ethBroadcaster)
		if err != nil {
			return nil, fmt.Errorf("không thể khởi tạo NewMiningService: %v", err)
		}
		app.miningService = miningService
		app.storageManager.SetMiningService(miningService)
	}

	// Initialize processors and routes
	app.initProcessors()
	app.initRoutes()
	return app, nil
}

// initProcessors initializes all processor components
func (app *App) initProcessors() {
	app.connectionProcessor, app.stateProcessor, app.transactionProcessor,
		app.blockProcessor, app.subscribeProcessor = processor.InitProcessors(
		app.connectionsManager,
		app.messageSender,
		app.transactionPool,
		FreeFeeAddresses,
		app.startLastBlock,
		app.keyPair.Address(),
		app.transactionStateDB,
		app.eventSystem,
		config.PathSmartContractStorage,
		app.config.ChainId.String(),
		app.node,
		app.storageManager,
		app.chainState,
		app.config.GenesisFilePath,
		app.config,
	)

	// Set node references
	app.blockProcessor.SetNode(app.node)

	// Wire account gate registration components to state processor
	if app.stateProcessor != nil {
		app.stateProcessor.SetRegistrationComponents(app.regRelay, app.regTracker)
	}

	// Set Raw Ethereum Converter for SendRawTransaction / SendRawTransactions (shared with RPC)
	app.transactionProcessor.SetRawEthConverter(app.ConvertRawEthTxToMetaTx)

	// Set Rollup System Event Interceptor.
	// NOTE: this TxValidatorPool-based interceptor is NOT part of the live BlockSTM execution
	// path (TrueBlockSTM never routes RollupSystemAddress txs through TxValidatorPool at all —
	// confirmed live: it silently executed them as plain zero-value transfers, so this callback
	// never fired and EventCreditObserved never credited any balance). Kept here as a harmless
	// legacy no-op; the real wiring is tx_processor.InitRollupSystemHandler below, which mirrors
	// exactly how PARENT_CHAIN_GATEWAY_CONTRACT_ADDRESS is dispatched from true_block_stm.go.
	app.transactionProcessor.SetRollupInterceptor(func(tx types.Transaction) bool {
		if tx.ToAddress() == rollup.RollupSystemAddress {
			// Dead path (see note above) with no per-call chainState available from this call
			// site; app.rollupStore/app.chainState are the best available fallback and are
			// harmless since this branch never actually runs against the live BlockSTM engine.
			if err := handleRollupSystemEvent(app, app.rollupStore, &accountStateDBAdapter{chainState: app.chainState}, tx.Data()); err != nil {
				logger.Error("❌ [ROLLUP-INTERCEPTOR] HandleSystemEvent failed: %v", err)
			} else {
				logger.Info("✅ [ROLLUP-INTERCEPTOR] Successfully handled Rollup System Event: Hash %s", tx.Hash().Hex())
			}
			return true // Handled
		}
		return false
	})

	tx_processor.InitRollupSystemHandler(rollupSystemEventDispatcherFunc(func(store rollup.Store, stateDB tx_processor.AccountStateAccessor, data []byte) error {
		return handleRollupSystemEvent(app, store, stateDB, data)
	}), app.accountRegistryHandler)

	// Initialize and wire HelpPay Sponsor Wallet Manager
	hpCfg := app.config.HelpPay
	if hpCfg.ConfigFile == "" {
		hpCfg.ConfigFile = config.JoinPathIfNotURL(app.config.Databases.RootPath, "helppay_wallets.json")
	}
	app.helpPayManager = helppay.NewManager(
		hpCfg,
		app.chainState,
		app.transactionProcessor,
		app.config.ChainId,
		app.config.Databases.RootPath,
	)
	app.transactionProcessor.SetHelpPayManager(app.helpPayManager)
	app.helpPayManager.SetSyncBroadcaster(raftfeed.BroadcastHelpPaySync)
	app.helpPayManager.SetStateFetcher(raftfeed.FetchHelpPayClusterState)
	raftfeed.RegisterHelpPaySyncHandler(app.helpPayManager.ApplySync)
	raftfeed.RegisterHelpPayStateHandler(app.helpPayManager.GetState)
	app.helpPayManager.Start()
}

// handleRollupSystemEvent applies a system event deterministically.
// store is passed as BOTH readStore and writeStore: it is the live block-execution store
// (newLiveRollupStore(chainState)), ensuring 100% deterministic state transitions and state root
// parity across all replicas, during normal execution, catchup sync, and post-restart block replay.
func handleRollupSystemEvent(app *App, store rollup.Store, stateDB rollup.AccountStateDB, data []byte) error {
	if rollup.IsAccountRegistrationPayload(data) {
		if app.accountRegistryHandler == nil {
			return errors.New("account registry handler not initialized")
		}
		err := app.accountRegistryHandler.Apply(stateDB, data)
		if err == nil && app.regWorker != nil {
			app.regWorker.WakeUp()
		}
		return err
	}
	var payload rollup.RollupSystemPayload
	if err := rollup.UnmarshalRollupSystemPayload(data, &payload); err != nil {
		return fmt.Errorf("failed to unmarshal RollupSystemPayload: %w", err)
	}
	err := app.crossNodeHandler.HandleSystemEvent(
		store,
		store,
		stateDB,
		payload.Event,
		payload.MsgID,
		payload.SourceSeq,
		payload.SourcePubKey,
		payload.DestPubKey,
		payload.PayloadHash,
	)
	if err == nil {
		// Event-driven wakeup: instantly trigger workers to advance without waiting for poll ticker
		if app.recvWorker != nil {
			app.recvWorker.WakeUp()
		}
		if app.sendWorker != nil {
			app.sendWorker.WakeUp()
		}
	}
	return err
}

// rollupSystemEventDispatcherFunc adapts a plain function to tx_processor.RollupSystemEventDispatcher.
type rollupSystemEventDispatcherFunc func(store rollup.Store, stateDB tx_processor.AccountStateAccessor, data []byte) error

func (f rollupSystemEventDispatcherFunc) HandleSystemEvent(store rollup.Store, stateDB tx_processor.AccountStateAccessor, data []byte) error {
	return f(store, stateDB, data)
}

// crossChainTransferDispatcherAdapter adapts *rollup.CrossNodeHandler (whose HandleTransfer
// takes rollup.AccountStateDB) to tx_processor.CrossChainTransferDispatcher (which takes
// tx_processor.AccountStateAccessor). Works because AccountStateAccessor's method set is a
// strict superset of rollup.AccountStateDB's, so any value satisfying the former automatically
// satisfies the latter — Go just won't infer that across two independently-named interfaces
// without an explicit adapter at the boundary.
type crossChainTransferDispatcherAdapter struct {
	h          *rollup.CrossNodeHandler
	sendWorker *rollup.SendWorker
}

func (a crossChainTransferDispatcherAdapter) HandleTransfer(
	store rollup.Store,
	stateDB tx_processor.AccountStateAccessor,
	toKey cm.PublicKey,
	sender e_common.Address,
	target e_common.Address,
	value *big.Int,
	payloadHash e_common.Hash,
) (e_common.Hash, error) {
	msgID, err := a.h.HandleTransfer(store, stateDB, toKey, sender, target, value, payloadHash)
	if err == nil && a.sendWorker != nil {
		a.sendWorker.WakeUp()
	}
	return msgID, err
}

// initRoutes initializes API routes
func (app *App) initRoutes() {
	r := map[string]func(t_network.Request) error{}
	limits := map[string]int{} // Request limits for each route

	routes.InitRoutes(
		r,
		limits,
		app.connectionProcessor,
		app.blockProcessor,
		app.stateProcessor,
		app.transactionProcessor,
		app.subscribeProcessor,
		app.messageSender,
	)

	// Node-level TCP routes (replacing libp2p stream protocols)
	if app.node != nil {
		r["FileTransfer"] = app.node.HandleFileTransfer
		// "FileRequest" is intentionally NOT routed: serving the data directory to any peer is disabled (see HandleFileRequest).
		r["FreeFeeRequest"] = app.node.HandleFreeFeeRequest
		r["FreeFeeResponse"] = app.node.HandleFreeFeeResponse
	}

	// Create socket server
	handler := network.NewHandler(r, limits)
	app.handler = handler
	socketCfg := network.DefaultConfig()
	// Small per-connection inbound buffer: readLoop checks loadTxAdmissionGate() directly before queueing to
	// requestChan, and keeping ConnRequestChanSize small (default 16 batches = 16,000 txs, overridable via
	// META_CONN_REQUEST_CHAN_SIZE) ensures TCP flow control pushes back on clients without large per-connection queues.
	connReqChanSize := 16
	if raw := os.Getenv("META_CONN_REQUEST_CHAN_SIZE"); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			connReqChanSize = v
		}
	}
	socketCfg.ConnRequestChanSize = connReqChanSize
	// Small per-connection outbound buffer. The default SendChanSize (500K slots, ~7.6 MiB) is allocated up front for every
	// accepted client connection; on a small node (pri-1a: 3.9 GB, no swap) a dozen reconnecting clients cost ~92 MiB of heap
	// plus allocation churn. 32768 slots (512 KiB) still absorbs a full block of receipts for one client; overridable via
	// META_CONN_SEND_CHAN_SIZE.
	connSendChanSize := 32768
	if raw := os.Getenv("META_CONN_SEND_CHAN_SIZE"); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			connSendChanSize = v
		}
	}
	socketCfg.ConnSendChanSize = connSendChanSize
	// Optional caps on concurrent client connections (unset keeps the server defaults: 1000 total, 100 per IP). They bound
	// the per-connection memory on small nodes by construction instead of relying on how many clients happen to connect.
	if raw := os.Getenv("META_MAX_CONNECTIONS"); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			socketCfg.MaxConnections = v
		}
	}
	if raw := os.Getenv("META_MAX_CONNECTIONS_PER_IP"); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			socketCfg.MaxConnectionsPerIP = v
		}
	}
	app.socketServer, _ = network.NewSocketServer(
		socketCfg,
		app.keyPair,
		app.connectionsManager,
		handler,
		app.config.Version,
	)
	if app.socketServer != nil && app.subscribeProcessor != nil {
		app.socketServer.AddOnDisconnectedCallBack(app.subscribeProcessor.RemoveSubcriber)
	}
}

// Run starts the application and its components
func (app *App) Run() error {
	// Initialize tracing if enabled
	if app.config.TraceEnabled {
		logger.Info("Initializing OpenTelemetry Tracing with endpoint: %s", app.config.TraceEndpoint)
		err := tracing.InitTracer("meta-node", app.config.TraceEndpoint)
		if err != nil {
			logger.Error("Failed to initialize OpenTelemetry: %v", err)
		}
	}

	// Add startup delay
	time.Sleep(3 * time.Second)

	// === START PPROF SERVER ===
	go func() {
		// Use a unique port for each node based on its existing RPC port (e.g. 8747 -> 6747)
		// Or simply parse from logic. For simplicity, we can use the config's RpcPort if available,
		// but since we want exactly 606X, we'll try to listen.
		// A simple way to avoid collisions is to try ports 6060-6069.
		for port := 6060; port < 6070; port++ {
			addr := fmt.Sprintf("127.0.0.1:%d", port)
			logger.Info("Attempting to start pprof server on %s", addr)
			if err := http.ListenAndServe(addr, nil); err == nil {
				break // Successfully bound
			}
		}
	}()

	// Initialize and start pruning manager
	if app.chainState != nil {
		app.pruningManager = pruning.NewPruningManager(&app.config.Pruning, app.chainState)
		app.pruningManager.Start()
	}

	// Start socket server in a goroutine
	go func() {
		if err := app.socketServer.Listen(app.config.ConnectionAddress); err != nil {
			if errors.Is(err, context.Canceled) {
				logger.Info("SocketServer listener stopped gracefully (context canceled)")
				return
			}
			logger.Error("FATAL ERROR: SocketServer Listen failed: %v", err)
			os.Exit(1)
		}
	}()
	//
	fileLogger, _ := loggerfile.NewFileLogger(fmt.Sprintf("App__" + ".log"))

	go func(logger *loggerfile.FileLogger) {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()

		var tickCount int
		var prevAnonMB uint64
		for range ticker.C {
			tickCount++
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			numGoroutines := runtime.NumGoroutine()

			memInfo, memErr := readProcMemBreakdown()
			anonMB := memInfo.AnonKB / 1024
			spike := memErr == nil && prevAnonMB > 0 && anonMB >= prevAnonMB+50
			if tickCount%3 != 0 && numGoroutines <= 1000 && !spike {
				continue
			}
			if memErr == nil {
				prevAnonMB = anonMB
			}

			native := mvm.GetNativeMemoryStats()
			heapInuseMB := m.HeapInuse / 1024 / 1024
			heapIdleUnrelMB := (m.HeapIdle - m.HeapReleased) / 1024 / 1024
			if m.HeapIdle < m.HeapReleased {
				heapIdleUnrelMB = 0
			}

			if memErr == nil {
				logger.Info("[MEM-DEBUG] goHeap=%dMB heapInuse=%dMB heapUnrel=%dMB sys=%dMB gc=%d goroutines=%d | osRSS=%dMB anon=%dMB file=%dMB fds=%d | cppAlloc=%dMB cppFree=%dMB cppMmap=%dMB xapianDB=%d",
					m.Alloc/1024/1024, heapInuseMB, heapIdleUnrelMB, m.Sys/1024/1024, m.NumGC, numGoroutines,
					memInfo.RssKB/1024, anonMB, memInfo.FileKB/1024, memInfo.FDs,
					native.Uordblks/1024/1024, native.Fordblks/1024/1024, native.Hblkhd/1024/1024, native.XapianInstances)
			} else {
				logger.Info("[MEM-DEBUG] goHeap=%dMB heapInuse=%dMB heapUnrel=%dMB sys=%dMB gc=%d goroutines=%d | cppAlloc=%dMB cppFree=%dMB cppMmap=%dMB xapianDB=%d",
					m.Alloc/1024/1024, heapInuseMB, heapIdleUnrelMB, m.Sys/1024/1024, m.NumGC, numGoroutines,
					native.Uordblks/1024/1024, native.Fordblks/1024/1024, native.Hblkhd/1024/1024, native.XapianInstances)
			}

			if numGoroutines > 1000 {
				logger.Info("⚠️  ALERT: Goroutine count > 1000! (current: %d)", numGoroutines)
			}
		}
	}(fileLogger)
	// Start appropriate services based on node type
	// We now always run as the primary unified execution engine (Master)
	app.blockProcessor.StartBackgroundWorkers()
	go app.blockProcessor.TxsProcessor2()

	// Start Rollup Workers (only on nodes that have a parent chain, see NewApp)
	if app.rollupEnabled && app.sendWorker != nil {
		go app.sendWorker.Start()
		go app.recvWorker.Start()
		go app.reclaimWorker.Start()
		if app.regWorker != nil {
			go app.regWorker.Start()
		}
		if app.regRelay != nil && app.config.AccountGateParentRegistered() {
			app.regRelay.Start()
		}
		if app.checkpointWorker != nil {
			app.checkpointWorker.Start()
		}
		if app.conservationRun != nil {
			go app.conservationRun()
		}
	}

	// Bắt đầu tiến trình tải dữ liệu history nếu là rpc node
	// MÔ HÌNH SYNC MỚI: Toàn bộ quá trình đồng bộ history nay đã được uỷ thác cho Rust, Go không tự sync nữa.
	// go app.blockProcessor.StartRPCHistorySync()

	// ── CRASH SAFETY: Periodic disk flush every 5 seconds ──────────────
	// Keeps NoSync for maximum write throughput but limits crash data loss
	// to ~5 seconds. Lost data is recoverable via peer sync.
	go app.periodicStorageFlusher()

	logger.Info("App is running")

	if app.keyPair != nil {
		logger.Info("================================================================================")
		logger.Info("Node Info - Address: %s", app.keyPair.Address().Hex())
		logger.Info("Node Info - Public Key: %x", app.keyPair.PublicKey().Bytes())
		logger.Info("================================================================================")
	}

	// Log validator information after app is fully initialized
	if app.chainState != nil {
		allValidators, startupErr := app.chainState.GetStakeStateDB().GetAllValidators()
		if startupErr != nil {
			logger.Error("Failed to get validators at startup: %v", startupErr)
		} else {
			logger.Info("Startup: Found %d validators in stake state DB", len(allValidators))
			for i, val := range allValidators {
				stake := val.TotalStakedAmount()
				logger.Info("  Validator %d: %s (name=%s, stake=%s, p2p=%s)",
					i+1, val.Address().Hex(), val.Name(), stake.String(), val.P2PAddress())
			}
			if len(allValidators) == 0 {
				logger.Warn("No validators found at startup! Rust will not be able to load committee.")
			}
		}
	} else {
		logger.Warn("chainState is nil at startup!")
	}

	storage.UpdateState(3)

	// ─── Final Readiness Signal ──────────────────────────────────────────
	peerCount := 0
	if app.node != nil {
		peerCount = len(app.node.Peers)
	}
	lastBlock := storage.GetLastBlockNumber()
	logger.Info("✅ [READY] Node fully operational: block=%d, peers=%d",
		lastBlock, peerCount)

	return nil
}

// GetAccountStateTrie retrieves the cached account state Trie or parses and caches it if missing.
func (app *App) GetAccountStateTrie(stateRoot e_common.Hash) (mt_trie.StateTrie, error) {
	trieCacheKey := stateRoot.Hex()
	if app.blockProcessor != nil {
		if cachedTrie, ok := app.blockProcessor.GetTrieCache(trieCacheKey); ok {
			if nomtTrie, ok := cachedTrie.(*mt_trie.NomtStateTrie); ok && app.chainState != nil {
				if nomtTrie.GetChangelogDB() == nil {
					nomtTrie.SetChangelogDB(app.chainState.GetChangelogDB())
				}
			}
			return cachedTrie, nil
		}
	}

	accountStateTrie, err := mt_trie.NewStateTrie(
		stateRoot,
		app.storageManager.GetStorageAccount(),
		true,
	)
	if err != nil {
		return nil, err
	}
	if nomtTrie, ok := accountStateTrie.(*mt_trie.NomtStateTrie); ok && app.chainState != nil {
		nomtTrie.SetChangelogDB(app.chainState.GetChangelogDB())
	}
	if app.blockProcessor != nil {
		app.blockProcessor.SetTrieCache(trieCacheKey, accountStateTrie)
	}
	return accountStateTrie, nil
}

// Stop gracefully stops the application and releases resources
func (app *App) Stop() {
	logger.Info("Stopping app...")
	if app.conservationStop != nil {
		select {
		case <-app.conservationStop:
		default:
			close(app.conservationStop)
		}
	}
	releaseHistoricalRebuildCache()

	// ═══════════════════════════════════════════════════════════════════════════
	// SHUTDOWN ORDERING FIX (May 2026):
	// Previously app.cancel() fired FIRST, which killed periodicStorageFlusher
	// before the commit pipeline could drain. If StopWait() took >30s
	// (SHUTDOWN_TIMEOUT), SIGKILL would fire and FlushAll never executed → data loss.
	//
	// New order:
	// 1. Stop non-critical services (txQueue, pruning, network)
	// 2. Drain commit pipeline (StopWait)
	// 3. Force-sync lastBlock + commit mappings + FlushAll
	// 4. THEN cancel context (stops periodicFlusher — no longer needed)
	// 5. Close databases
	// ═══════════════════════════════════════════════════════════════════════════

	// Phase 1: Stop non-critical services that don't need the context

	if app.helpPayManager != nil {
		app.helpPayManager.Stop()
	}

	if app.pruningManager != nil {
		app.pruningManager.Stop()
	}

	if app.sendWorker != nil {
		app.sendWorker.Stop()
	}
	if app.recvWorker != nil {
		app.recvWorker.Stop()
	}
	if app.reclaimWorker != nil {
		app.reclaimWorker.Stop()
	}
	if app.regWorker != nil {
		app.regWorker.Stop()
	}
	if app.regRelay != nil {
		app.regRelay.Stop()
	}
	if app.checkpointWorker != nil {
		app.checkpointWorker.Stop()
	}
	if app.regTracker != nil {
		app.regTracker.Stop()
	}

	// Stop server non-blocking so it doesn't block the critical DB flush if clients hang
	if app.socketServer != nil {
		go app.socketServer.Stop()
	}

	// Phase 2: Drain commit pipeline — blocks until all pending commits are flushed
	if app.blockProcessor != nil {
		app.blockProcessor.StopWait()
	}

	// Phase 3: Force-sync all data to disk

	// CRITICAL (Mar 2026): Force-sync lastBlock to disk BEFORE FlushAll.
	// This ensures the lastBlockHashKey survives even if the process is killed
	// during FlushAll. Without this, a crash can lose the block pointer and
	// cause genesis re-initialization on restart, wiping all state.
	if app.blockProcessor != nil && app.chainState != nil {
		lastBlock := app.blockProcessor.GetLastBlock()
		if lastBlock != nil {
			blockDB := app.chainState.GetBlockDatabase()
			if blockDB != nil {
				if err := blockDB.SaveLastBlockSync(lastBlock); err != nil {
					logger.Error("❌ [SHUTDOWN] Failed to sync-save lastBlock: %v", err)
				} else {
					logger.Info("✅ [SHUTDOWN] lastBlock #%d synced to disk (hash=%s, gei=%d)",
						lastBlock.Header().BlockNumber(),
						lastBlock.Header().Hash().Hex()[:18]+"...",
						lastBlock.Header().GlobalExecIndex())
				}
			}
		}
	}

	// This ensures zero data loss during clean shutdown.
	// Without this, PebbleDB Close() flushes each DB independently,
	// but LazyPebbleDB memory caches may not be written yet.
	if app.storageManager != nil {
		logger.Info("💾 [SHUTDOWN] Flushing all databases to disk...")
		flushStart := time.Now()

		// CRITICAL (Apr 2026): Flush blockchain memory mappings (dirtyStorage) to LevelDB.
		// This ensures BlockNumberHashKey is saved so that GetBlockHashByNumber doesn't
		// fail on restart, which would cause DAG-RESET to incorrectly shift the epoch_base.
		if bc := blockchain.GetBlockChainInstance(); bc != nil {
			if err := bc.Commit(); err != nil {
				logger.Error("❌ [SHUTDOWN] Failed to commit blockchain mappings: %v", err)
			} else {
				logger.Info("✅ [SHUTDOWN] Blockchain mappings flushed to LevelDB")
			}
		}

		if err := app.storageManager.FlushAll(); err != nil {
			logger.Error("❌ [SHUTDOWN] FlushAll error: %v", err)
		} else {
			logger.Info("✅ [SHUTDOWN] FlushAll completed in %v", time.Since(flushStart))
		}
	}

	// Phase 4: NOW cancel context — periodicFlusher no longer needed since we just flushed
	app.cancel()

	// Write clean shutdown sentinel file — startup uses this to skip expensive
	// integrity checks after clean shutdown (only run full check after crash/SIGKILL)
	app.writeCleanShutdownSentinel()

	// Phase 5: Close databases
	mt_trie.CloseNomtDB()

	if trie_database.GetTrieDatabaseManager() != nil {
		trie_database.GetTrieDatabaseManager().CloseAllTrieDatabases()
	}
	if app.storageManager != nil {
		app.storageManager.CloseAll()
	}

	if app.explorerSearch != nil {
		app.explorerSearch.Close()
	}
	if app.explorerReadOnlySearch != nil {
		app.explorerReadOnlySearch.Close()
	}

	logger.Info("App stopped.")
}

// initBackupDB configures shared Pebble cache/memtable sizes BEFORE any PebbleDB opens,
// then opens and registers backupDB.
func (app *App) initBackupDB() error {
	storage.SetSharedPebbleCacheSize(app.config.Databases.PebbleCacheSizeMB)
	storage.SetSharedPebbleMemTableSize(app.config.Databases.PebbleMemTableSizeMB)

	backupDB, err := storage.NewShardelDB(
		config.JoinPathIfNotURL(app.config.BackupPath, config.PathBackup),
		1, 2,
		app.config.DBType,
		config.JoinPathIfNotURL(app.config.BackupPath, config.PathBackup),
	)
	if err != nil {
		return fmt.Errorf("failed to create backup DB: %v", err)
	}
	if err := backupDB.Open(); err != nil {
		return fmt.Errorf("failed to open backup DB: %v", err)
	}
	return app.storageManager.AddStorageBackupDb(backupDB)
}

// initExplorer initializes the primary Xapian explorer search service and, when enabled,
// the secondary read-only Xapian explorer search service.
func (app *App) initExplorer() error {
	if !app.config.IsExplorer {
		return nil
	}

	dbPath := app.config.ExplorereDbPath
	explorerSearch, err := explorer.NewExplorerSearchService(dbPath, app.config.ExplorerQueueSize, app.config.ExplorerWorkerCount)
	if err != nil {
		return fmt.Errorf("không thể khởi tạo ExplorerSearchService: %v", err)
	}
	app.explorerSearch = explorerSearch
	app.storageManager.SetExplorerSearchService(explorerSearch)

	if app.config.ExplorerReadOnlyEnabled() {
		dbPathReadOnly := app.config.ExplorereReadOnlyDbPath
		explorerReadOnlySearch, err := explorer.NewExplorerSearchService(dbPathReadOnly, app.config.ExplorerQueueSize, app.config.ExplorerWorkerCount)
		if err != nil {
			explorerSearch.Close()
			app.explorerSearch = nil
			app.storageManager.SetExplorerSearchService(nil)
			return fmt.Errorf("không thể khởi tạo ExplorerSearchService: %v", err)
		}
		app.explorerReadOnlySearch = explorerReadOnlySearch

		// Store the read-only explorer service separately so callers that
		// expect the read-only instance don't get a nil receiver.
		app.storageManager.SetExplorerSearchServiceReadOnly(explorerReadOnlySearch)
	} else {
		logger.Info("ℹ️ [EXPLORER] Read-only ExplorerSearchService disabled (is_explorer_read_only=false)")
	}
	return nil
}

// ConvertAddressMapToStringSlice converts a map of addresses to a slice of hex strings
func ConvertAddressMapToStringSlice(addressMap map[e_common.Address]struct{}) []string {
	addresses := make([]string, 0, len(addressMap))
	for addr := range addressMap {
		addresses = append(addresses, addr.Hex())
	}
	sort.Strings(addresses)
	return addresses
}

// ConvertStringSliceToAddressMap converts a slice of hex strings to a map of addresses
func ConvertStringSliceToAddressMap(addresses []string) map[e_common.Address]struct{} {
	addressMap := make(map[e_common.Address]struct{}, len(addresses))
	for _, addrStr := range addresses {
		addr := e_common.HexToAddress(addrStr)
		addressMap[addr] = struct{}{}
	}
	return addressMap
}

// periodicStorageFlusher runs every 10 seconds to flush all PebbleDB memtables
// to disk. This works with the "NoSync + Periodic Flush" strategy:
//   - Normal writes use pebble.NoSync (zero overhead)
//   - This goroutine periodically forces memtable → SST flush
//   - Maximum data loss on crash: ~10 seconds (recoverable from peers)
//   - Clean shutdown (SIGTERM → Stop()) calls FlushAll() → zero data loss
//
// CHANGED (Mar 2026): Interval increased from 5s to 10s because LazyPebbleDB.Flush()
// now does a full memtable→SST flush (not just Go cache→memtable). Also writes
// periodic lastBlock backup file for crash recovery.
func (app *App) periodicStorageFlusher() {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	logger.Info("🔄 [CRASH SAFETY] Started periodic storage flusher (interval=10s)")

	flushCount := 0
	for {
		select {
		case <-app.ctx.Done():
			logger.Info("🛑 [CRASH SAFETY] Periodic storage flusher stopped")
			return
		case <-ticker.C:
			if app.storageManager != nil {
				// CRITICAL (May 2026): Commit dirty blockchain mappings (blockNumber→hash)
				// to PebbleDB memtable BEFORE FlushAll. Without this, dirty mappings
				// accumulate in memory and are lost if the node crashes between flushes.
				if bc := blockchain.GetBlockChainInstance(); bc != nil {
					if err := bc.Commit(); err != nil {
						logger.Error("❌ [CRASH SAFETY] Periodic blockchain mapping commit error: %v", err)
					}
				}
				if err := app.storageManager.FlushAll(); err != nil {
					logger.Error("❌ [CRASH SAFETY] Periodic FlushAll error: %v", err)
				}
			}

			// Periodic lastBlock backup (every 3rd flush = every 30 seconds)
			flushCount++
			if flushCount%3 == 0 && app.blockProcessor != nil && app.chainState != nil {
				lastBlock := app.blockProcessor.GetLastBlock()
				if lastBlock != nil {
					blockDB := app.chainState.GetBlockDatabase()
					if blockDB != nil {
						if err := blockDB.SaveLastBlockBackup(lastBlock); err != nil {
							logger.Warn("⚠️  [CRASH SAFETY] Periodic lastBlock backup failed: %v", err)
						}
					}
				}
			}
		}
	}
}

// REMOVED: initExecutor() - Không còn cần thiết, đã có runSocketExecutor() trong blockProcessor

// ═══════════════════════════════════════════════════════════════════════════
// CLEAN SHUTDOWN SENTINEL (May 2026)
// Writes a marker file on clean shutdown. On startup, if this file is missing,
// it means the node crashed or was SIGKILL'd — run full integrity checks.
// If present, skip expensive checks (clean shutdown = all data flushed).
// ═══════════════════════════════════════════════════════════════════════════

const cleanShutdownFile = ".clean_shutdown"

func (app *App) writeCleanShutdownSentinel() {
	if app.config == nil || app.config.Databases.RootPath == "" {
		return
	}
	sentinelPath := filepath.Join(app.config.Databases.RootPath, cleanShutdownFile)
	data := []byte(fmt.Sprintf("%d", time.Now().Unix()))
	if err := os.WriteFile(sentinelPath, data, 0644); err != nil {
		logger.Warn("⚠️ [SHUTDOWN] Failed to write clean shutdown sentinel: %v", err)
	} else {
		logger.Info("✅ [SHUTDOWN] Clean shutdown sentinel written to %s", sentinelPath)
	}
}

// WasCleanShutdown checks if the previous shutdown was clean.
// Returns true if the sentinel file exists (clean shutdown).
// Always removes the sentinel file so the next crash/SIGKILL is detected.
func (app *App) WasCleanShutdown() bool {
	if app.config == nil || app.config.Databases.RootPath == "" {
		return false
	}
	sentinelPath := filepath.Join(app.config.Databases.RootPath, cleanShutdownFile)
	_, err := os.Stat(sentinelPath)
	if err != nil {
		logger.Warn("⚠️ [STARTUP] No clean shutdown indicator found — previous shutdown was unclean (crash/SIGKILL)")
		return false
	}
	// Remove sentinel so the NEXT crash is detected
	os.Remove(sentinelPath)
	logger.Info("✅ [STARTUP] Clean shutdown detected — skipping expensive integrity checks")
	return true
}

type procMemBreakdown struct {
	RssKB  uint64
	AnonKB uint64
	FileKB uint64
	FDs    int
}

func parseProcKBField(line string) (uint64, error) {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0, fmt.Errorf("unexpected /proc/self/status line format: %q", line)
	}
	return strconv.ParseUint(fields[1], 10, 64)
}

// readProcMemBreakdown reads OS RSS, anonymous RSS, file-backed RSS (KiB), and open FD count.
func readProcMemBreakdown() (procMemBreakdown, error) {
	var out procMemBreakdown
	f, err := os.Open("/proc/self/status")
	if err != nil {
		return out, err
	}
	defer f.Close()

	var foundRSS bool
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "VmRSS:"):
			kb, err := parseProcKBField(line)
			if err != nil {
				return out, fmt.Errorf("readProcMemBreakdown: parse VmRSS: %w", err)
			}
			out.RssKB = kb
			foundRSS = true
		case strings.HasPrefix(line, "RssAnon:"):
			if kb, err := parseProcKBField(line); err == nil {
				out.AnonKB = kb
			}
		case strings.HasPrefix(line, "RssFile:"):
			if kb, err := parseProcKBField(line); err == nil {
				out.FileKB = kb
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return out, err
	}
	if !foundRSS {
		return out, fmt.Errorf("readProcMemBreakdown: VmRSS not found in /proc/self/status")
	}

	if fdDir, err := os.Open("/proc/self/fd"); err == nil {
		if names, err := fdDir.Readdirnames(-1); err == nil {
			out.FDs = len(names)
		}
		_ = fdDir.Close()
	}
	return out, nil
}

// readProcessRSSKB đọc dung lượng RSS (Resident Set Size) thật của tiến trình
// hiện tại từ /proc/self/status — không phải runtime.MemStats (chỉ thấy Go
// heap, bỏ sót mọi phân bổ bộ nhớ phía cgo/C++ như Xapian/MVM interpreter
// đang chạy chung tiến trình qua cgo). Đây là chỉ số duy nhất phản ánh đúng
// mức bộ nhớ mà kernel/OOM-killer thực sự nhìn thấy.
// Trả về KB; lỗi nếu không phải Linux hoặc không đọc được /proc/self/status.
func readProcessRSSKB() (uint64, error) {
	b, err := readProcMemBreakdown()
	if err != nil {
		return 0, err
	}
	return b.RssKB, nil
}

// verifyParentChainID queries the Parent Chain status and ensures that its chain ID
// matches the local execution node configuration. If the parent chain is unreachable,
// it logs a warning and allows startup to proceed (relay will stay in PENDING status).
func verifyParentChainID(client parentchain.Client, localChainID uint64) error {
	if client == nil {
		metrics.ParentChainIDMismatch.Set(0)
		return nil
	}
	status, err := client.GetStatus()
	if err != nil {
		logger.Warn("Failed to query parent chain status at startup: %v (continuing with configured chain ID %d)", err, localChainID)
		metrics.ParentChainIDMismatch.Set(0)
		return nil
	}
	if status.ChainID > 0 && status.ChainID != localChainID {
		metrics.ParentChainIDMismatch.Set(1)
		return fmt.Errorf("parent chain ID mismatch: parent reports %d, local config has %d", status.ChainID, localChainID)
	}
	metrics.ParentChainIDMismatch.Set(0)
	return nil
}

// durableKV makes every relay write durable (fsync) before it returns. Registration requests are rare, so the cost is
// negligible, and a request the user was told is PENDING must survive a crash or power loss.
type durableKV struct{ storage.Storage }

func (d durableKV) Put(key, value []byte) error {
	if err := d.Storage.Put(key, value); err != nil {
		return err
	}
	return storage.SyncDurable(d.Storage)
}

func (d durableKV) Delete(key []byte) error {
	if err := d.Storage.Delete(key); err != nil {
		return err
	}
	return storage.SyncDurable(d.Storage)
}

// raftCheckpointSourceAdapter adapts app state and blockchain for CheckpointWorker.
type raftCheckpointSourceAdapter struct{}

func (a *raftCheckpointSourceAdapter) IsLeader() bool {
	return raftfeed.IsLeader()
}

func (a *raftCheckpointSourceAdapter) AttestedBlock() uint64 {
	return raftfeed.AttestedBlock()
}

func (a *raftCheckpointSourceAdapter) BlockAt(n uint64) (e_common.Hash, e_common.Hash, bool) {
	bc := blockchain.GetBlockChainInstance()
	if bc == nil {
		return e_common.Hash{}, e_common.Hash{}, false
	}
	blk := bc.GetBlockByNumber(n)
	if blk == nil || blk.Header() == nil {
		return e_common.Hash{}, e_common.Hash{}, false
	}
	return blk.Header().Hash(), blk.Header().AccountStatesRoot(), true
}

func (a *raftCheckpointSourceAdapter) LastPrunedBlock() uint64 {
	bc := blockchain.GetBlockChainInstance()
	if bc == nil {
		return 0
	}
	return bc.GetLastPrunedBlockNumber()
}

type selfRegistrationParent interface {
	GetAccountRegistry(userAddress e_common.Address) (cm.PublicKey, bool, error)
	SendRegisterAccount(userAddress e_common.Address, floatIdentityKey cm.PublicKey, userSig []byte, clusterSig cm.Sign) (e_common.Hash, error)
	SendRegisterCluster(clusterID uint64) (e_common.Hash, error)
}

type nodeSelfRegistrar struct {
	mu          sync.Mutex
	acctDone    bool
	clusterDone bool
}

// done reports whether both account and cluster registrations have completed successfully.
func (r *nodeSelfRegistrar) done() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.acctDone && r.clusterDone
}

// ensure checks account and cluster registration independently and only marks each done once
// verified on Parent Chain or submitted without error, so transient Parent outages retry on
// subsequent leadership transitions and an already-registered account still registers the cluster.
func (r *nodeSelfRegistrar) ensure(parent selfRegistrationParent, addr e_common.Address, pubKey cm.PublicKey, clusterSig cm.Sign, clusterID uint64) {
	if parent == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.acctDone {
		if _, registered, err := parent.GetAccountRegistry(addr); err == nil && registered {
			r.acctDone = true
			logger.Info("Node account %s already registered on Parent Chain; skipping account self-registration", addr.Hex())
		} else {
			if _, regErr := parent.SendRegisterAccount(addr, pubKey, nil, clusterSig); regErr != nil {
				logger.Warn("Failed to register account on parent chain: %v", regErr)
			} else {
				r.acctDone = true
			}
		}
	}

	if !r.clusterDone {
		if _, regErr := parent.SendRegisterCluster(clusterID); regErr != nil {
			logger.Warn("Failed to submit cluster registration to parent chain: %v", regErr)
		} else {
			r.clusterDone = true
		}
	}
}

type registrationRelayAdapter struct {
	relay *rollup.RegistrationRelay
}

func toRaftRegistrationStatus(res rollup.RegistrationResult) raftfeed.RegistrationStatusResult {
	out := raftfeed.RegistrationStatusResult{
		Status: string(res.Status),
		Reason: res.Reason,
	}
	if res.HomeCluster != nil {
		out.HomeCluster = fmt.Sprintf("0x%x", res.HomeCluster[:])
	}
	return out
}

func (a *registrationRelayAdapter) Submit(addr e_common.Address, userSig []byte) (raftfeed.RegistrationStatusResult, error) {
	res, err := a.relay.Submit(addr, userSig)
	if err != nil {
		if errors.Is(err, rollup.ErrRegistrationBusy) {
			return raftfeed.RegistrationStatusResult{}, fmt.Errorf("%w: %v", raftfeed.ErrRegistrationBusy, err)
		}
		return raftfeed.RegistrationStatusResult{}, err
	}
	return toRaftRegistrationStatus(res), nil
}

func (a *registrationRelayAdapter) Status(addr e_common.Address) raftfeed.RegistrationStatusResult {
	return toRaftRegistrationStatus(a.relay.Status(addr))
}
