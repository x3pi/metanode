package main

import (
	"bytes"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	mt_common "github.com/meta-node-blockchain/meta-node/pkg/common"
	"github.com/meta-node-blockchain/meta-node/pkg/filters"
	"github.com/meta-node-blockchain/meta-node/pkg/logger"
	"github.com/meta-node-blockchain/meta-node/pkg/rollup/raftfeed"

	"github.com/ethereum/go-ethereum/rpc"
	lru "github.com/hashicorp/golang-lru/v2"
)

var (
	errInvalidBlockRange      = errors.New("invalid block range params")
	errExceedMaxTopics        = errors.New("exceed max topics")
	ErrInvalidSig             = errors.New("invalid transaction v, r, s values")
	errInvalidCredentials     = errors.New("invalid credentials")
	errPasswordNotConfigured  = errors.New("admin password is not configured")
	errAdminFromBrowserOrigin = errors.New("admin API refuses requests carrying a browser Origin header")
	errDevnetRPCDisabled      = errors.New("devnet-only RPC is disabled (set devnet_rpc=true in the node config on a devnet)")
	errInvalidTypeState       = errors.New("invalid type state")
	errStateNotReady          = errors.New("state not ready")
)

const maxTopics = 4

const maxLogsPerRequest = 5000

// The maximum number of allowed topics within a topic criteria
const limitBlockRange = 10000

const (
	rpcServerReadTimeout       = 120 * time.Second
	rpcServerWriteTimeout      = 120 * time.Second
	rpcServerIdleTimeout       = 180 * time.Second
	rpcServerReadHeaderTimeout = 30 * time.Second
)

// RPCTransaction represents a transaction that will serialize to the RPC representation of a transaction
type RPCTransaction struct {
	BlockHash           *common.Hash                 `json:"blockHash"`
	BlockNumber         *hexutil.Big                 `json:"blockNumber"`
	From                common.Address               `json:"from"`
	Gas                 hexutil.Uint64               `json:"gas"`
	GasPrice            *hexutil.Big                 `json:"gasPrice"`
	GasFeeCap           *hexutil.Big                 `json:"maxFeePerGas,omitempty"`
	GasTipCap           *hexutil.Big                 `json:"maxPriorityFeePerGas,omitempty"`
	MaxFeePerBlobGas    *hexutil.Big                 `json:"maxFeePerBlobGas,omitempty"`
	Hash                common.Hash                  `json:"hash"`
	Input               hexutil.Bytes                `json:"input"`
	Nonce               hexutil.Uint64               `json:"nonce"`
	To                  *common.Address              `json:"to"`
	TransactionIndex    *hexutil.Uint64              `json:"transactionIndex"`
	Value               *hexutil.Big                 `json:"value"`
	Type                hexutil.Uint64               `json:"type"`
	Accesses            *types.AccessList            `json:"accessList,omitempty"`
	ChainID             *hexutil.Big                 `json:"chainId,omitempty"`
	BlobVersionedHashes []common.Hash                `json:"blobVersionedHashes,omitempty"`
	AuthorizationList   []types.SetCodeAuthorization `json:"authorizationList,omitempty"`
	V                   *hexutil.Big                 `json:"v"`
	R                   *hexutil.Big                 `json:"r"`
	S                   *hexutil.Big                 `json:"s"`
	YParity             *hexutil.Uint64              `json:"yParity,omitempty"`
	GroupID             *hexutil.Uint64              `json:"groupId,omitempty"`
}

// OverrideAccount indicates the overriding fields of account during the execution
// of a message call.
// Note, state and stateDiff can't be specified at the same time. If state is
// set, message execution will only use the data in the given state. Otherwise
// if stateDiff is set, all diff will be applied first and then execute the call
// message.
type OverrideAccount struct {
	Nonce            *hexutil.Uint64             `json:"nonce"`
	Code             *hexutil.Bytes              `json:"code"`
	Balance          *hexutil.Big                `json:"balance"`
	State            map[common.Hash]common.Hash `json:"state"`
	StateDiff        map[common.Hash]common.Hash `json:"stateDiff"`
	MovePrecompileTo *common.Address             `json:"movePrecompileToAddress"`
}

// StateOverride is the collection of overridden accounts.
type StateOverride map[common.Address]OverrideAccount

// BlockGasInfo holds precomputed block gas values for O(1) receipt and block queries.
type BlockGasInfo struct {
	TotalGasUsed  uint64
	CumulativeGas []uint64 // Cumulative gas up to transaction index i
}

// MetaAPI xử lý các RPC calls của Ethereum
type MetaAPI struct {
	App    *App // Export field Client
	events *filters.EventSystem

	// ── Cached results (avoid allocations on hot path) ──
	cachedChainId        hexutil.Big  // Never changes — set once at init
	cachedGasPrice       *hexutil.Big // Hardcoded value — set once at init
	cachedMaxPriorityFee *hexutil.Big // Hardcoded value — set once at init
	blockGasCache        *lru.Cache[common.Hash, *BlockGasInfo]
	callCache            *ethCallCache
	callCacheOnce        sync.Once
}

func (api *MetaAPI) getCallCache() *ethCallCache {
	api.callCacheOnce.Do(func() {
		if api.callCache == nil {
			api.callCache = newEthCallCache(defaultEthCallCacheMaxBytes, defaultEthCallCacheMaxEntry)
		}
	})
	return api.callCache
}

// initCaches pre-computes values that never change or change rarely.
// Called once when the MetaAPI is created.
func (api *MetaAPI) initCaches() {
	// ChainId never changes
	api.cachedChainId = hexutil.Big(*api.App.config.ChainId)

	gasPrice := big.NewInt(int64(mt_common.MINIMUM_BASE_FEE))
	hexGasPrice := hexutil.Big(*gasPrice)
	api.cachedGasPrice = &hexGasPrice

	// MaxPriorityFeePerGas: 0 for flat fee model (ADR D2)
	priority := big.NewInt(0)
	hexPriority := hexutil.Big(*priority)
	api.cachedMaxPriorityFee = &hexPriority

	if gasCache, err := lru.New[common.Hash, *BlockGasInfo](2048); err == nil {
		api.blockGasCache = gasCache
	}
	api.getCallCache()
}

// decodeHash parses a hex-encoded 32-byte hash. The input may optionally
// be prefixed by 0x and can have a byte length up to 32.
func decodeHash(s string) (h common.Hash, inputLength int, err error) {
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		s = s[2:]
	}
	if (len(s) & 1) > 0 {
		s = "0" + s
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		return common.Hash{}, 0, errors.New("hex string invalid")
	}
	if len(b) > 32 {
		return common.Hash{}, len(b), errors.New("hex string too long, want at most 32 bytes")
	}
	return common.BytesToHash(b), len(b), nil
}

func (api *MetaAPI) ChainId() (hexutil.Big, error) {
	return api.cachedChainId, nil
}

// NetAPI implements the standard Ethereum `net_*` namespace using pre-cached static values.
type NetAPI struct {
	version string
}

// Version returns the network/chain ID as a decimal string (`net_version`).
func (n *NetAPI) Version() string {
	return n.version
}

// Web3API implements the standard Ethereum `web3_*` namespace using a static client identifier.
type Web3API struct {
	clientVersion string
}

// ClientVersion returns the static node client version (`web3_clientVersion`).
func (w *Web3API) ClientVersion() string {
	return w.clientVersion
}

type revertError struct {
	error
	reason string
}

// ErrorData returns the hex encoded revert reason.
func (e *revertError) ErrorData() interface{} {
	return e.reason
}

// ErrorCode returns the JSON error code for a revert.
// See: https://github.com/ethereum/wiki/wiki/JSON-RPC-Error-Codes-Improvement-Proposal
func (e *revertError) ErrorCode() int {
	return 3
}

// newRevertError creates a revertError instance with the provided revert data.
func newRevertError(revert []byte) *revertError {
	err := vm.ErrExecutionReverted
	reason, errUnpack := abi.UnpackRevert(revert)
	if errUnpack == nil {
		err = fmt.Errorf("%w: %v", vm.ErrExecutionReverted, reason)
	}
	return &revertError{
		error:  err,
		reason: hexutil.Encode(revert),
	}
}

func newError(err error, revert []byte) *revertError {
	return &revertError{
		error:  err,
		reason: hexutil.Encode(revert),
	}
}

type LogData struct {
	Address          string   `json:"address"`
	Topics           []string `json:"topics"`
	Data             string   `json:"data"`
	BlockNumber      string   `json:"blockNumber"`
	TransactionHash  string   `json:"transactionHash"`
	TransactionIndex string   `json:"transactionIndex"`
	BlockHash        string   `json:"blockHash"`
	LogIndex         string   `json:"logIndex"`
	Removed          bool     `json:"removed"`
}

type JsonData struct {
	Logs []LogData `json:"logs"`
}

type Header struct {
	Number uint64
	Hash   common.Hash
}

// BlockOverrides is a set of header fields to override.
type BlockOverrides struct {
	Number        *hexutil.Big
	Difficulty    *hexutil.Big // No-op if we're simulating post-merge calls.
	Time          *hexutil.Uint64
	GasLimit      *hexutil.Uint64
	FeeRecipient  *common.Address
	PrevRandao    *common.Hash
	BaseFeePerGas *hexutil.Big
	BlobBaseFee   *hexutil.Big
}

// Apply overrides the given header fields into the given block context.
func (o *BlockOverrides) Apply(blockCtx *vm.BlockContext) {
	if o == nil {
		return
	}
	if o.Number != nil {
		blockCtx.BlockNumber = o.Number.ToInt()
	}
	if o.Difficulty != nil {
		blockCtx.Difficulty = o.Difficulty.ToInt()
	}
	if o.Time != nil {
		blockCtx.Time = uint64(*o.Time)
	}
	if o.GasLimit != nil {
		blockCtx.GasLimit = uint64(*o.GasLimit)
	}
	if o.FeeRecipient != nil {
		blockCtx.Coinbase = *o.FeeRecipient
	}
	if o.PrevRandao != nil {
		blockCtx.Random = o.PrevRandao
	}
	if o.BaseFeePerGas != nil {
		blockCtx.BaseFee = o.BaseFeePerGas.ToInt()
	}
	if o.BlobBaseFee != nil {
		blockCtx.BlobBaseFee = o.BlobBaseFee.ToInt()
	}
}

// MakeHeader returns a new header object with the overridden
// fields.
// Note: MakeHeader ignores BlobBaseFee if set. That's because
// header has no such field.
func (o *BlockOverrides) MakeHeader(header *types.Header) *types.Header {
	if o == nil {
		return header
	}
	h := types.CopyHeader(header)
	if o.Number != nil {
		h.Number = o.Number.ToInt()
	}
	if o.Difficulty != nil {
		h.Difficulty = o.Difficulty.ToInt()
	}
	if o.Time != nil {
		h.Time = uint64(*o.Time)
	}
	if o.GasLimit != nil {
		h.GasLimit = uint64(*o.GasLimit)
	}
	if o.FeeRecipient != nil {
		h.Coinbase = *o.FeeRecipient
	}
	if o.PrevRandao != nil {
		h.MixDigest = *o.PrevRandao
	}
	if o.BaseFeePerGas != nil {
		h.BaseFee = o.BaseFeePerGas.ToInt()
	}
	return h
}

// Thêm hàm khởi tạo server
func NewServer(app *App) *http.ServeMux {

	server := rpc.NewServer()

	customAPI := &MetaAPI{App: app, events: app.eventSystem}
	customAPI.initCaches()
	if err := server.RegisterName("eth", customAPI); err != nil {
		logger.Error("[FATAL] Không thể đăng ký API custom: %v", err)
		logger.SyncFileLog()
		os.Exit(1)
	}

	adminApi := &AdminApi{App: app, events: app.eventSystem, meta: customAPI}

	if err := server.RegisterName("admin", adminApi); err != nil {
		logger.Error("[FATAL] Không thể đăng ký API adminApi: %v", err)
		logger.SyncFileLog()
		os.Exit(1)
	}

	if app.config.Debug {
		debugApi := &DebugApi{App: app}

		if err := server.RegisterName("debug", debugApi); err != nil {
			logger.Error("[FATAL] Không thể đăng ký API debugApi: %v", err)
			logger.SyncFileLog()
			os.Exit(1)
		}
	}

	// MtnAPI được di chuyển sang file riêng
	mtnAPI := NewMtnAPI(app, customAPI) // Sử dụng hàm NewMtnAPI để tạo instance
	if err := server.RegisterName("mtn", mtnAPI); err != nil {
		logger.Error("[FATAL] Không thể đăng ký API MtnAPI: %v", err)
		logger.SyncFileLog()
		os.Exit(1)
	}

	// HelpPay sponsor wallet management API
	helppayAPI := NewHelpPayAPI(app)
	if err := server.RegisterName("helppay", helppayAPI); err != nil {
		logger.Error("[FATAL] Không thể đăng ký API helppay: %v", err)
		logger.SyncFileLog()
		os.Exit(1)
	}

	netVersion := ""
	if app != nil && app.config != nil && app.config.ChainId != nil {
		netVersion = app.config.ChainId.String()
	}
	if err := server.RegisterName("net", &NetAPI{version: netVersion}); err != nil {
		logger.Error("[FATAL] Không thể đăng ký API net: %v", err)
		logger.SyncFileLog()
		os.Exit(1)
	}
	if err := server.RegisterName("web3", &Web3API{clientVersion: "MetaNode/v1.0.0"}); err != nil {
		logger.Error("[FATAL] Không thể đăng ký API web3: %v", err)
		logger.SyncFileLog()
		os.Exit(1)
	}

	corsMiddleware := publicCORSHandler

	// Rate limiter middleware (global + per-IP)
	rateLimiter := NewRPCRateLimiter(&app.config.RpcRateLimit)

	// Metrics collector
	metricsCollector := NewMetricsCollector(app)
	metricsCollector.SetRateLimiterStatsFunc(rateLimiter.GetStats)
	// Wire circuit breaker stats from P2P handler if available
	if app.handler != nil {
		metricsCollector.SetCircuitBreakerStatsFunc(app.handler.GetCircuitBreakerStats)
	}
	app.metricsCollector = metricsCollector

	// ethSendRawTxMiddleware intercepts eth_sendRawTransaction calls from
	// MetaMask/standard Ethereum wallets (single hex param) and routes them
	// to SendRawEthTransaction() for in-process ETH→MetaTx conversion.
	//
	// PERFORMANCE: Only reads body when Content-Length > 100 bytes.
	// Read-only calls (eth_blockNumber ~60B, eth_chainId ~55B) skip
	// body reading entirely → zero allocation overhead.
	ethSendRawTxMiddleware := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Only intercept POST to /
			if r.Method != http.MethodPost || r.URL.Path != "/" {
				next.ServeHTTP(w, r)
				return
			}

			// FAST PATH: eth_sendRawTransaction payloads are always large
			// (typically >200 bytes due to the hex-encoded signed tx).
			// Simple read calls like eth_blockNumber/chainId are ~55-65 bytes.
			// Skip body inspection entirely for small requests.
			if r.ContentLength >= 0 && r.ContentLength < 100 {
				next.ServeHTTP(w, r)
				return
			}

			// Read body (limit to 8MB for safety)
			bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
			r.Body.Close()
			if err != nil || len(bodyBytes) == 0 {
				next.ServeHTTP(w, r)
				return
			}

			// Quick check: does the body contain eth_sendRawTransaction?
			if !bytes.Contains(bodyBytes, []byte("eth_sendRawTransaction")) {
				// Not our target — restore body and pass through
				r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
				next.ServeHTTP(w, r)
				return
			}

			// Parse JSON-RPC request
			var rpcReq struct {
				Jsonrpc string        `json:"jsonrpc"`
				Method  string        `json:"method"`
				Params  []interface{} `json:"params"`
				Id      interface{}   `json:"id"`
			}
			if err := json.Unmarshal(bodyBytes, &rpcReq); err != nil {
				r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
				next.ServeHTTP(w, r)
				return
			}

			// Only intercept eth_sendRawTransaction with exactly 1 param (MetaMask format)
			if rpcReq.Method != "eth_sendRawTransaction" || len(rpcReq.Params) != 1 {
				r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
				next.ServeHTTP(w, r)
				return
			}

			// Extract the hex-encoded raw tx from the single param
			rawTxHex, ok := rpcReq.Params[0].(string)
			if !ok || rawTxHex == "" {
				r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
				next.ServeHTTP(w, r)
				return
			}

			// Decode hex to bytes
			rawTxHex = strings.TrimPrefix(rawTxHex, "0x")
			txBytes, err := hex.DecodeString(rawTxHex)
			if err != nil {
				writeJSONRPCError(w, rpcReq.Id, -32602, "Invalid raw transaction hex data")
				return
			}

			// Delegate to SendRawEthTransaction (in-process, no HTTP round-trip)
			txHash, err := customAPI.SendRawEthTransaction(r.Context(), txBytes)
			if err != nil {
				var revErr *revertError
				if errors.As(err, &revErr) {
					writeJSONRPCError(w, rpcReq.Id, revErr.ErrorCode(), revErr.Error())
				} else {
					writeJSONRPCError(w, rpcReq.Id, -32000, err.Error())
				}
				return
			}

			// Return standard JSON-RPC success response
			resp := map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      rpcReq.Id,
				"result":  txHash.Hex(),
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(resp)
		})
	}

	// Sử dụng mux để xử lý cả HTTP và WebSocket
	mux := http.NewServeMux()

	// Middleware chain: CORS → Rate Limiter → ETH SendRawTx Intercept → RPC Server
	httpHandler := corsMiddleware(rateLimiter.Middleware(ethSendRawTxMiddleware(server)))
	mux.Handle("/", httpHandler)

	// Prometheus metrics endpoint (standard Prometheus text format)
	mux.Handle("/metrics", promhttp.Handler())
	// Backward-compatible JSON metrics endpoint
	mux.Handle("/metrics/json", metricsCollector)
	// Enhanced /health endpoint (Liveness)
	mux.Handle("/health", corsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		status := map[string]interface{}{
			"status": "ok",
		}

		if app != nil {
			keyStatus, warn := app.CommitteeKeyStatus()
			status["committee_key"] = keyStatus
			if warn != "" {
				status["committee_key_warning"] = sanitizeHealthWarning(warn)
			}
			if app.blockProcessor != nil {
				lastBlock := app.blockProcessor.GetLastBlock()
				if lastBlock != nil && lastBlock.Header() != nil {
					status["block"] = lastBlock.Header().BlockNumber()
					status["epoch"] = lastBlock.Header().Epoch()

					// Calculate block age
					blockTimeMs := lastBlock.Header().TimeStamp()
					if blockTimeMs > 0 {
						blockAgeMs := time.Now().UnixNano()/1e6 - int64(blockTimeMs)
						status["last_block_age_ms"] = blockAgeMs
					}
				}
			}
			if raftfeed.Enabled() {
				status["consensus_mode"] = "raft"
				status["is_leader"] = raftfeed.IsLeader()
				status["role"] = raftfeed.Role()
				status["ready"] = raftfeed.Ready()
				status["isolated"] = raftfeed.Isolated()
				status["failed"] = raftfeed.Failed()
				if lid := raftfeed.LeaderID(); lid != "" {
					status["leader_id"] = lid
				}
			}
		}

		json.NewEncoder(w).Encode(status)
	})))

	// /readiness endpoint (Readiness Probe)
	mux.Handle("/readiness", corsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		ready := true
		checks := map[string]string{
			"db": "ok",
		}

		if app == nil || app.blockProcessor == nil || app.blockProcessor.GetLastBlock() == nil {
			ready = false
			checks["db"] = "not_initialized"
		}

		if app != nil {
			keyStatus, warn := app.CommitteeKeyStatus()
			checks["committee_key"] = keyStatus
			if keyStatus == "mismatch" {
				ready = false
				checks["committee_key_warning"] = sanitizeHealthWarning(warn)
			}
			if raftOK, raftState := raftReadinessStatus(raftfeed.Enabled(), raftfeed.GetNode() != nil, raftfeed.Isolated(), raftfeed.Failed()); raftState != "" {
				checks["raft"] = raftState
				if !raftOK {
					ready = false
				}
			}
		}

		status := map[string]interface{}{
			"ready":  ready,
			"checks": checks,
		}

		if !ready {
			w.WriteHeader(http.StatusServiceUnavailable)
		} else {
			w.WriteHeader(http.StatusOK)
		}
		json.NewEncoder(w).Encode(status)
	})))

	// Pipeline monitoring endpoints
	mux.HandleFunc("/pipeline/stats", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		data, err := app.blockProcessor.GetPipelineStatsJSON()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Write(data)
	})
	mux.HandleFunc("/pipeline/reset", pipelineResetHandler(app))

	// Áp dụng middleware vào handler WebSocket (giới hạn theo từng message/RPC call)
	wsHandler := rateLimiter.WebsocketMiddleware(server.WebsocketHandler([]string{"*"}))
	mux.Handle("/ws", wsHandler)
	if app.config.Debug {
		debugApi := &DebugApi{App: app}
		mux.Handle("/debug/logs/ws", corsMiddleware(http.HandlerFunc(debugApi.HandleLogStreamWS)))
		mux.Handle("/debug/logs/content", corsMiddleware(http.HandlerFunc(debugApi.ServeLogPreview)))
	}

	return mux
}

// writeJSONRPCError writes a standard JSON-RPC error response.
// Used by the ethSendRawTxMiddleware for MetaMask interception.
func writeJSONRPCError(w http.ResponseWriter, id interface{}, code int, message string) {
	resp := map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      id,
		"error": map[string]interface{}{
			"code":    code,
			"message": message,
		},
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// rawKeyRegex matches raw hex key or secret material (48+ consecutive hex characters)
var rawKeyRegex = regexp.MustCompile(`(?i)(0x)?([0-9a-f]{4})[0-9a-f]{40,}([0-9a-f]{4})`)

// sanitizeHealthWarning ensures no full secret or raw key material (>48 hex chars) leaks over public endpoints.
func sanitizeHealthWarning(warn string) string {
	if warn == "" {
		return ""
	}
	return rawKeyRegex.ReplaceAllString(warn, "${1}${2}...${3}")
}

// pipelineResetHandler clears the pipeline counters. It is an operator action (curl/CLI): it needs POST, the admin
// password in the X-Admin-Password header, and no browser Origin header (a browser request is a cross-site request).
func pipelineResetHandler(app *App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("Origin") != "" {
			http.Error(w, errAdminFromBrowserOrigin.Error(), http.StatusForbidden)
			return
		}
		configured := strings.TrimSpace(app.config.Securepassword)
		if configured == "" {
			http.Error(w, errPasswordNotConfigured.Error(), http.StatusForbidden)
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Admin-Password")), []byte(app.config.Securepassword)) != 1 {
			http.Error(w, errInvalidCredentials.Error(), http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		app.blockProcessor.ResetPipelineStats()
		w.Write([]byte(`{"status":"reset"}`))
	}
}

// raftReadinessStatus reports whether a Raft replica should remain in the load-balancer pool.
// Returns unhealthy (503) only on permanent isolation (Tier 2) or fatal failure, never on transient
// queue backpressure, election, or draining.
func raftReadinessStatus(enabled, hasNode, isolated, failed bool) (ok bool, state string) {
	if !enabled || !hasNode {
		return true, ""
	}
	if isolated {
		return false, "isolated"
	}
	if failed {
		return false, "failed"
	}
	return true, "ok"
}

// publicCORSHandler wraps browser-facing public endpoints with wildcard CORS headers and a 2-hour
// preflight cache (Access-Control-Max-Age: 7200) to eliminate repeated browser OPTIONS requests.
// Admin, debug, and pipeline endpoints do NOT receive CORS headers.
func publicCORSHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" || r.URL.Path == "/ws" || r.URL.Path == "/health" || r.URL.Path == "/readiness" {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Methods", "POST, GET, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
			w.Header().Set("Access-Control-Max-Age", "7200")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}
