package trie

import (
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	e_common "github.com/ethereum/go-ethereum/common"

	"github.com/meta-node-blockchain/meta-node/pkg/fatal"
	"github.com/meta-node-blockchain/meta-node/pkg/logger"
	"github.com/meta-node-blockchain/meta-node/pkg/nomt_ffi"
	"github.com/meta-node-blockchain/meta-node/pkg/state_changelog"
	"github.com/meta-node-blockchain/meta-node/pkg/storage"
	"github.com/meta-node-blockchain/meta-node/pkg/trie/node"
)

// ═══════════════════════════════════════════════════════════════════════════════
// NomtStateTrie — NOMT-backed StateTrie for maximum throughput
//
// Uses thrumdev/nomt via CGo FFI for all state storage operations.
// NOMT provides:
//   - O(1) random reads via Beatree (B-Tree variant optimized for SSDs)
//   - O(K) merkle root computation per block (K = dirty entries)
//   - Native io-uring support for async SSD I/O on Linux
//   - Zero Go GC overhead for trie operations (all memory in Rust)
//
// Key Mapping:
//   MetaNode uses 20-byte addresses. NOMT requires 32-byte KeyPaths.
//   We use Keccak256(address) as the KeyPath to ensure uniform distribution
//   across the binary trie (NOMT performs best with uniformly distributed keys).
//
// Thread Safety:
//   - Get() is safe for concurrent reads (NOMT supports many readers).
//   - Update/BatchUpdate buffer changes in Go dirty map.
//   - Hash()/Commit() are single-threaded (called from IntermediateRoot under lock).
// ═══════════════════════════════════════════════════════════════════════════════

// ═══════════════════════════════════════════════════════════════════════════════
// ATOMIC POINTER SWAP ARCHITECTURE (Lock-Free Reads)
//
// PROBLEM: The old RWMutex design caused all 64 server workers to stall during
// Commit() because Commit() held n.mu.Lock() during slow FFI operations
// (BatchWrite + session.Finish = seconds), blocking all Get() calls that
// needed n.mu.RLock() for dirty/committing map lookups.
//
// SOLUTION: Split state into:
//   1. nomtReadView — immutable snapshot, swapped atomically (~1ns to read)
//   2. Writer-private state — only accessed by the single block-processor goroutine
//   3. Session state — protected by dedicated sessionMu (never held during FFI reads)
//
// INVARIANTS:
//   - readView is ALWAYS non-nil after construction
//   - readView.dirty and readView.committing maps are IMMUTABLE after Store()
//   - Writer creates new maps, never mutates published ones
//   - Only one writer (block processor) calls Update/BatchUpdate/Commit
// ═══════════════════════════════════════════════════════════════════════════════

type NomtPersistenceState uint32

const (
	NomtPersistencePending NomtPersistenceState = iota
	NomtPersistenceDurable
	NomtPersistenceFailed
)

type NomtPersistenceTicket struct {
	state atomic.Uint32
}

func NewNomtPersistenceTicket() *NomtPersistenceTicket {
	t := &NomtPersistenceTicket{}
	t.state.Store(uint32(NomtPersistencePending))
	return t
}

func (t *NomtPersistenceTicket) State() NomtPersistenceState {
	if t == nil {
		return NomtPersistenceDurable
	}
	return NomtPersistenceState(t.state.Load())
}

func (t *NomtPersistenceTicket) SetState(s NomtPersistenceState) {
	if t != nil {
		// Terminal state machine: only transition from Pending to target state (Durable or Failed).
		// Once in a terminal state, it cannot be changed.
		t.state.CompareAndSwap(uint32(NomtPersistencePending), uint32(s))
	}
}

// nomtReadView is an immutable snapshot of trie state for lock-free readers.
// Once stored via atomic.Pointer.Store(), the maps inside MUST NOT be mutated.
// Readers call atomic.Pointer.Load() (~1ns) to get a consistent view.
type nomtReadView struct {
	dirty        map[string]*nomtDirtyEntry // uncommitted changes (current block)
	committing   map[string]*nomtDirtyEntry // being flushed to disk (previous block)
	commitTicket *NomtPersistenceTicket     // shared persistence ticket across clones
	rootHash     e_common.Hash              // last committed NOMT root
}

// NomtStateTrie implements StateTrie using NOMT as the backing store.
type NomtStateTrie struct {
	handle *nomt_ffi.Handle

	// namespace prefix for key isolation: different tries (AccountState, StakeState, etc.)
	// share the same NOMT database but use different namespace prefixes so their keys
	// don't collide. e.g. "acct:" for accounts, "stake:" for validators.
	namespace []byte

	// ─── LOCK-FREE READ PATH ────────────────────────────────────────────
	// Readers (Get, GetAll, Hash, HasUncommittedChanges) use atomic.Load()
	// which costs ~1ns and NEVER blocks, even during Commit() FFI operations.
	readView atomic.Pointer[nomtReadView]

	// ─── WRITER-PRIVATE STATE (protected by writerMu) ──────────────────
	// Only the block-processor goroutine accesses these fields.
	// writerMu serializes Update/BatchUpdate/Commit calls.
	writerMu   sync.RWMutex
	wDirty     map[string]*nomtDirtyEntry // live mutable dirty map
	wOldValues map[string][]byte          // pre-commit values for replication
	wOldLoaded map[string]bool            // tracks which old values were loaded
	Prefix     []byte

	// registry is a thread-safe registry of all known keys shared across trie clones.
	registry *sharedRegistry

	// ─── SESSION STATE (protected by sessionMu) ────────────────────────
	// Separate from writerMu to allow session drain without blocking writes.
	sessionMu              sync.Mutex
	sessionInitMu          sync.Mutex // Serializes session creation FFI
	activeSession          *nomt_ffi.Session
	pendingFinishedSession *nomt_ffi.FinishedSession
	pendingCommitTicket    *NomtPersistenceTicket

	// pendingChangelog holds changelog entries generated during Commit
	// to be asynchronously flushed to disk during CommitPayload.
	// pendingPreImages captures [rawKey, oldVal] undo entries when changelogDB is nil
	// (validator nodes) so fork rollback can restore Genesis/Snapshot keys exactly.
	pendingChangelog      []state_changelog.StateChange
	pendingPreImages      [][2][]byte
	pendingChangelogBlock uint64
	pendingCommittingMap  map[string]*nomtDirtyEntry

	// lastCommitBatch for network replication (protected by writerMu)
	lastCommitBatch [][2][]byte

	isHash            bool
	isReplicationSync bool

	// tracks if knownKeys was modified since last commit
	registryChanged bool

	// Optional state changelog DB for historical queries
	changelogDB *state_changelog.StateChangelogDB

	// currentCommitBlock tracks the block number for the current commit
	currentCommitBlock uint64

	// commitWg waits for background CommitAsync operations
	commitWg sync.WaitGroup

	// asyncErr stores any error that occurred during background commits
	asyncErr atomic.Pointer[error]
}

type nomtDirtyEntry struct {
	originalKey []byte   // original 20-byte address
	keyPath     [32]byte // Keccak256(namespace + originalKey) — NOMT key
	value       []byte   // serialized account state
}

// Compile-time check: NomtStateTrie must implement StateTrie.
var _ StateTrie = (*NomtStateTrie)(nil)

// NomtSessionToFlush holds a finished session and its associated handle for deferred flushing.
type NomtSessionToFlush struct {
	Session *nomt_ffi.FinishedSession
	Handle  *nomt_ffi.Handle
}

// FlushNomtSessions performs disk I/O synchronously for a batch of sessions.
func FlushNomtSessions(sessions []NomtSessionToFlush) error {
	for _, s := range sessions {
		s.Handle.LockCommitPayload()
		err := s.Session.CommitPayload(s.Handle)
		s.Handle.UnlockCommitPayload()
		if err != nil {
			return err
		}
	}
	return nil
}

// nomtRegistryKeyPrefix is used to store the keys registry in NOMT.
// DEPRECATED: Registry is now stored in a separate file, NOT in the NOMT Merkle trie.
const nomtRegistryKeyPrefix = "__nomt_registry__:"

// SharedContractStorageNamespace is the NOMT namespace shared by every contract's storage. Its state cannot
// be rebuilt by wiping the handle (the changelog only holds keys that changed, not the full state), so crash
// recovery rolls it back IN PLACE using the changelog and then verifies the resulting root.
const SharedContractStorageNamespace = "smart_contract_storage"

// addressToKeyPath converts a MetaNode address (20 bytes) to a NOMT KeyPath (32 bytes)
// using Keccak256 for uniform distribution across the binary trie.
// The namespace prefix ensures key isolation between different trie instances.
func addressToKeyPathWithNamespace(namespace, key []byte) [32]byte {
	if string(namespace) == SharedContractStorageNamespace && len(key) == 52 {
		// CRITICAL FIX: The dummyTrie used for crash recovery alignment passes 52-byte keys
		// (20-byte address + 32-byte slot). We must reconstruct the correct keyPrefix
		// "smart_contract_storage_<hex_addr>" to match normal execution hashing.
		addr := hex.EncodeToString(key[:20])
		slot := key[20:]
		keyPrefix := "smart_contract_storage_" + addr
		return keccak256Hash([]byte(keyPrefix), slot)
	}
	if len(namespace) == 0 {
		return keccak256Hash(key)
	}
	return keccak256Hash(namespace, key)
}

// registryKeyPath returns the NOMT KeyPath for storing the keys registry.
// DEPRECATED: Only used for backward-compatible loading from old NOMT data.
func registryKeyPath(namespace []byte) [32]byte {
	return keccak256Hash([]byte(nomtRegistryKeyPrefix), namespace)
}

// ═══════════════════════════════════════════════════════════════════════════════
// FILE-BASED REGISTRY — Persists knownKeys OUTSIDE the NOMT Merkle trie.
//
// The registry was previously stored as a special entry inside the NOMT trie,
// which caused persistent fork divergence because:
//  1. registryChanged flag is volatile in-memory state that diverges after restarts
//  2. Replication wrote registry at a different NOMT key path than native execution
//  3. Old-value tracking for registry depended on CommitPayload timing
//
// By storing the registry in a separate file, it has ZERO impact on the Merkle
// root computation, completely eliminating these sources of non-determinism.
// ═══════════════════════════════════════════════════════════════════════════════

type sharedRegistry struct {
	mu        sync.RWMutex
	keys      map[string][]byte
	persistMu sync.Mutex

	// pendingNew holds raw keys inserted into `keys` since the last
	// persistRegistryToFile() flush. Draining this instead of re-cloning
	// the whole `keys` map keeps per-commit persistence O(new keys in this
	// block) instead of O(total accounts ever seen) — see persistRegistryToFile.
	pendingNew [][]byte
}

// registryFilePath returns the filesystem path for storing a namespace's key registry.
func registryFilePath(handlePath string, namespace string) string {
	dir := filepath.Dir(handlePath)
	return filepath.Join(dir, "nomt_registry_"+namespace+".bin")
}

var (
	registryCacheMu sync.RWMutex
	registryCache   = make(map[string]*sharedRegistry) // key: dbPath + ":" + namespace
)

// clearAllNomtRegistryCache clears all cached NOMT key registries when handles are closed.
func clearAllNomtRegistryCache() {
	registryCacheMu.Lock()
	defer registryCacheMu.Unlock()
	registryCache = make(map[string]*sharedRegistry)
}

// getSharedRegistry loads the sharedRegistry from a file or checks the memory cache first.
// It returns a pointer to the globally shared registry to prevent memory leaks from cloning.
func getSharedRegistry(handlePath string, namespace string) *sharedRegistry {
	cacheKey := handlePath + ":" + namespace

	// Check memory cache first
	registryCacheMu.RLock()
	if cached, ok := registryCache[cacheKey]; ok {
		registryCacheMu.RUnlock()
		return cached
	}
	registryCacheMu.RUnlock()

	// Cache miss: load from disk
	knownKeys := make(map[string][]byte)
	filePath := registryFilePath(handlePath, namespace)

	data, err := os.ReadFile(filePath)
	if err == nil {
		offset := 0
		for offset < len(data) {
			if offset >= len(data) {
				break
			}
			keyLen := int(data[offset])
			offset++
			if offset+keyLen > len(data) {
				break
			}
			origKey := make([]byte, keyLen)
			copy(origKey, data[offset:offset+keyLen])
			offset += keyLen
			hexKey := hex.EncodeToString(origKey)
			knownKeys[hexKey] = origKey
		}
	}

	reg := &sharedRegistry{keys: knownKeys}

	// Update cache (handle concurrent creation)
	registryCacheMu.Lock()
	if existing, ok := registryCache[cacheKey]; ok {
		registryCacheMu.Unlock()
		return existing
	}
	registryCache[cacheKey] = reg
	registryCacheMu.Unlock()

	if len(knownKeys) > 0 {
		logger.Info("[NomtStateTrie] ✅ Loaded %d known keys from registry FILE (namespace=%s)", len(knownKeys), namespace)
	}
	return reg
}

// updateRegistryCache is no longer needed because registryCache stores a pointer to sharedRegistry.
func (n *NomtStateTrie) updateRegistryCache() {
	// No-op
}

// persistRegistryToFile appends newly-registered keys to the registry file.
// This is called after each Commit to ensure the registry is durable.
//
// PERF: this used to clone+sort+rewrite the ENTIRE `keys` map (O(total
// accounts ever seen)) on every single commit. Under sustained load where
// most transactions touch a brand-new address (e.g. the tps_blast_cc load
// tester, which mints a fresh recipient per TX), that fired on nearly every
// block, and with 150k+ accumulated accounts the clone+sort+7MB-rewrite
// measurably added to "TX Execution" wall time (traced via block phase
// logs: TX Execution grew 5-10x across a sustained test run while
// IntermediateRoot — the actual Merkle root computation — stayed flat,
// pointing at this registry bookkeeping rather than NOMT itself).
//
// Instead, only the keys added since the last flush (n.registry.pendingNew)
// are appended to the file, making this O(new keys in this block) instead
// of O(total accounts). The on-disk format is an unordered sequence of
// length-prefixed keys, so appending is compatible with the existing
// getSharedRegistry() loader without any format change; duplicate keys
// across appends are harmless (the loader just overwrites the map entry
// with the same value).
func (n *NomtStateTrie) persistRegistryToFile() {
	n.registry.mu.Lock()
	if len(n.registry.pendingNew) == 0 {
		n.registry.mu.Unlock()
		return
	}
	pending := n.registry.pendingNew
	n.registry.pendingNew = nil
	n.registry.mu.Unlock()

	dbPath := n.handle.GetPath()
	namespace := string(n.namespace)
	filePath := registryFilePath(dbPath, namespace)

	n.commitWg.Add(1)
	go func(keys [][]byte, path string, reg *sharedRegistry) {
		defer n.commitWg.Done()

		var data []byte
		for _, origKey := range keys {
			if len(origKey) > 255 {
				continue
			}
			data = append(data, byte(len(origKey)))
			data = append(data, origKey...)
		}
		if len(data) == 0 {
			return
		}

		// Prevent concurrent file writes for the same registry
		reg.persistMu.Lock()
		defer reg.persistMu.Unlock()

		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		if err != nil {
			logger.Warn("[NomtStateTrie] Failed to open registry file %s for append: %v", path, err)
			return
		}
		defer f.Close()
		if _, err := f.Write(data); err != nil {
			logger.Warn("[NomtStateTrie] Failed to append to registry file %s: %v", path, err)
		}
	}(pending, filePath, n.registry)
}

// persistRegistryFullRewrite clones, sorts, and atomically rewrites the
// ENTIRE registry file from n.registry.keys. Unlike persistRegistryToFile,
// this is O(total accounts) and is only meant for the rare administrative
// path where the whole in-memory map was just rebuilt from scratch (e.g.
// snapshot/handle reset), where an incremental append would be incomplete.
func (n *NomtStateTrie) persistRegistryFullRewrite() {
	n.registry.mu.Lock()
	if n.registry.keys == nil || len(n.registry.keys) == 0 {
		n.registry.pendingNew = nil
		n.registry.mu.Unlock()
		dbPath := n.handle.GetPath()
		namespace := string(n.namespace)
		filePath := registryFilePath(dbPath, namespace)
		n.commitWg.Add(1)
		go func(path string, reg *sharedRegistry) {
			defer n.commitWg.Done()
			reg.persistMu.Lock()
			defer reg.persistMu.Unlock()
			_ = os.Remove(path)
		}(filePath, n.registry)
		return
	}
	cloned := make(map[string][]byte, len(n.registry.keys))
	for k, v := range n.registry.keys {
		cloned[k] = v
	}
	// A full rewrite subsumes any not-yet-flushed incremental appends.
	n.registry.pendingNew = nil
	n.registry.mu.Unlock()

	dbPath := n.handle.GetPath()
	namespace := string(n.namespace)

	filePath := registryFilePath(dbPath, namespace)

	n.commitWg.Add(1)
	go func(keys map[string][]byte, path string, reg *sharedRegistry) {
		defer n.commitWg.Done()

		// Prevent concurrent file writes for the same registry
		reg.persistMu.Lock()
		defer reg.persistMu.Unlock()

		sortedKeys := make([]string, 0, len(keys))
		for hexKey := range keys {
			sortedKeys = append(sortedKeys, hexKey)
		}
		sort.Strings(sortedKeys)

		var data []byte
		for _, hexKey := range sortedKeys {
			origKey := keys[hexKey]
			if len(origKey) > 255 {
				continue
			}
			data = append(data, byte(len(origKey)))
			data = append(data, origKey...)
		}

		tmpPath := path + ".tmp"
		if err := os.WriteFile(tmpPath, data, 0644); err != nil {
			logger.Warn("[NomtStateTrie] Failed to write temp registry file %s: %v", tmpPath, err)
			return
		}
		if err := os.Rename(tmpPath, path); err != nil {
			logger.Warn("[NomtStateTrie] Failed to rename temp registry file %s: %v", tmpPath, err)
		}
	}(cloned, filePath, n.registry)
}

// RegisterKnownKey safely adds a key to the registry map.
// This is used for recovering missing validators from the authoritative epoch cache.
func (n *NomtStateTrie) RegisterKnownKey(key []byte) {
	n.registry.mu.Lock()
	defer n.registry.mu.Unlock()
	if n.registry.keys == nil {
		n.registry.keys = make(map[string][]byte)
	}
	hexKey := hex.EncodeToString(key)
	if _, exists := n.registry.keys[hexKey]; !exists {
		n.registry.pendingNew = append(n.registry.pendingNew, key)
	}
	n.registry.keys[hexKey] = key
	logger.Debug("[NomtStateTrie] Registered recovered known key: %s", hexKey)
}

// NewNomtStateTrie creates a new NomtStateTrie backed by the given NOMT handle.
// namespace isolates keys: different callers (AccountState, StakeState) MUST use
// different namespaces to prevent data corruption.
func NewNomtStateTrie(handle *nomt_ffi.Handle, isHash bool, namespace string) *NomtStateTrie {
	rootBytes, err := handle.Root()
	var rootHash e_common.Hash
	if err == nil {
		rootHash = e_common.BytesToHash(rootBytes[:])
	}

	skipRegistry := strings.HasPrefix(namespace, "smart_contract_storage") || namespace == "transaction_state" || namespace == "receipts"
	var reg *sharedRegistry

	if skipRegistry {
		reg = &sharedRegistry{keys: make(map[string][]byte)}
	} else {
		reg = getSharedRegistry(handle.GetPath(), namespace)

		// Backward compatibility: if no file-based registry, try loading from NOMT
		reg.mu.Lock()
		if len(reg.keys) == 0 {
			regKey := registryKeyPath([]byte(namespace))
			regData, found, readErr := handle.StateDbGet(regKey)
			if readErr == nil && found && len(regData) > 0 {
				offset := 0
				for offset < len(regData) {
					if offset >= len(regData) {
						break
					}
					keyLen := int(regData[offset])
					offset++
					if offset+keyLen > len(regData) {
						break
					}
					origKey := make([]byte, keyLen)
					copy(origKey, regData[offset:offset+keyLen])
					offset += keyLen
					hexKey := hex.EncodeToString(origKey)
					reg.keys[hexKey] = origKey
				}
				logger.Info("[NomtStateTrie] ✅ Migrated %d known keys from NOMT registry to file (namespace=%s)", len(reg.keys), namespace)
			} else {
				logger.Info("[NomtStateTrie] ⚠️ No registry found for namespace=%s (fresh start)", namespace)
			}
		}
		reg.mu.Unlock()
	}

	t := &NomtStateTrie{
		handle:            handle,
		namespace:         []byte(namespace),
		wDirty:            make(map[string]*nomtDirtyEntry),
		wOldValues:        make(map[string][]byte),
		wOldLoaded:        make(map[string]bool),
		registry:          reg,
		isHash:            isHash,
		isReplicationSync: false,
		registryChanged:   false,
	}
	// Initialize the atomic read view with empty maps and the current root hash.
	// This MUST be done before any Get() call.
	t.readView.Store(&nomtReadView{
		dirty:      make(map[string]*nomtDirtyEntry),
		committing: nil,
		rootHash:   rootHash,
	})
	return t
}

// publishReadView atomically publishes a new immutable snapshot for lock-free readers.
// The maps passed in MUST NOT be mutated after this call.
func (n *NomtStateTrie) publishReadView(dirty, committing map[string]*nomtDirtyEntry, rootHash e_common.Hash, ticket ...*NomtPersistenceTicket) {
	var t *NomtPersistenceTicket
	if len(ticket) > 0 && ticket[0] != nil {
		t = ticket[0]
	} else if committing != nil {
		if cur := n.loadReadView(); cur != nil {
			t = cur.commitTicket
		}
	}
	n.readView.Store(&nomtReadView{
		dirty:        dirty,
		committing:   committing,
		commitTicket: t,
		rootHash:     rootHash,
	})
}

// CanEvict implements EvictableStateTrie for NomtStateTrie.
// It verifies that there are no uncommitted changes in memory and that all
// committing data has been made durable on disk via its persistence ticket.
func (n *NomtStateTrie) CanEvict() bool {
	if n == nil {
		return true
	}
	if n.HasUnbatchedChanges() {
		return false
	}
	view := n.loadReadView()
	if view == nil {
		return true
	}
	if view.commitTicket != nil && view.commitTicket.State() != NomtPersistenceDurable {
		return false
	}
	if len(view.committing) > 0 && view.commitTicket == nil {
		return false
	}
	return true
}

// loadReadView returns the current read view for lock-free access. ~1ns cost.
func (n *NomtStateTrie) loadReadView() *nomtReadView {
	return n.readView.Load()
}

// cloneDirtyMap creates a shallow copy of a dirty entry map.
// Used to produce immutable snapshots for readView — the cloned map
// will never be mutated after publishing, preventing concurrent map panics.
func cloneDirtyMap(src map[string]*nomtDirtyEntry) map[string]*nomtDirtyEntry {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]*nomtDirtyEntry, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// SetChangelogDB sets the state changelog database for historical querying.
func (n *NomtStateTrie) SetChangelogDB(db *state_changelog.StateChangelogDB) {
	n.writerMu.Lock()
	defer n.writerMu.Unlock()
	n.changelogDB = db
}

// GetChangelogDB gets the state changelog database for historical querying.
func (n *NomtStateTrie) GetChangelogDB() *state_changelog.StateChangelogDB {
	n.writerMu.RLock()
	defer n.writerMu.RUnlock()
	return n.changelogDB
}

// SetCurrentCommitBlock sets the block number for the upcoming commit.
func (n *NomtStateTrie) SetCurrentCommitBlock(blockNumber uint64) {
	n.writerMu.Lock()
	defer n.writerMu.Unlock()
	n.currentCommitBlock = blockNumber
}

func (n *NomtStateTrie) GetCurrentCommitBlock() uint64 {
	n.writerMu.RLock()
	defer n.writerMu.RUnlock()
	return n.currentCommitBlock
}

// SetReplicationSync configures the trie to bypass registry tracking and modifications.
// This is critical during block synchronization (ApplyNomtReplicationBatches) where
// the registry keys are replicated directly via bytes, and tracking them dynamically
// would erroneously include the registry key itself inside the registry list,
// modifying its layout and causing divergent Merkle Roots.
func (n *NomtStateTrie) SetReplicationSync(syncMode bool) {
	n.writerMu.Lock()
	n.isReplicationSync = syncMode
	n.writerMu.Unlock()
}

// ═══════════════════════════════════════════════════════════════════════════════
// StateTrie interface implementation
// ═══════════════════════════════════════════════════════════════════════════════

// Get retrieves the value for a key from NOMT. O(1) via Beatree.
// LOCK-FREE: Uses atomic.Pointer.Load() (~1ns) instead of RWMutex.RLock().
// This eliminates the pipeline stall where Commit() held the write lock during
// slow FFI operations, blocking all concurrent Get() calls from server workers.
func (n *NomtStateTrie) Get(key []byte) ([]byte, error) {
	hexKey := hex.EncodeToString(key)

	n.writerMu.RLock()
	if entry, ok := n.wDirty[hexKey]; ok {
		n.writerMu.RUnlock()
		return entry.value, nil
	}
	n.writerMu.RUnlock()

	// Atomic load — ZERO contention, ~1ns, NEVER blocks
	view := n.loadReadView()

	// Check dirty first (current block's uncommitted changes)
	if view.dirty != nil {
		if entry, ok := view.dirty[hexKey]; ok {
			return entry.value, nil
		}
	}
	// Check committing (previous block's changes being flushed to disk)
	if view.committing != nil {
		if entry, ok := view.committing[hexKey]; ok {
			return entry.value, nil
		}
	}

	// Read from NOMT (thread-safe, no lock needed)
	keyPath := addressToKeyPathWithNamespace(n.namespace, key)
	val, found, err := n.handle.StateDbGet(keyPath)
	if err != nil {
		return nil, fmt.Errorf("nomt read error for key %x: %w", key, err)
	}
	if !found {
		return nil, nil // key not found is not an error
	}
	return val, nil
}

// GetLockFree retrieves the value for a key from NOMT without taking any lock.
// This is safe to call concurrently even during Commit() because it bypasses writerMu.
func (n *NomtStateTrie) GetLockFree(key []byte) ([]byte, error) {
	hexKey := hex.EncodeToString(key)

	// Atomic load — ZERO contention, ~1ns, NEVER blocks
	view := n.loadReadView()

	// Check dirty first (current block's uncommitted changes)
	if view.dirty != nil {
		if entry, ok := view.dirty[hexKey]; ok {
			return entry.value, nil
		}
	}
	// Check committing (previous block's changes being flushed to disk)
	if view.committing != nil {
		if entry, ok := view.committing[hexKey]; ok {
			return entry.value, nil
		}
	}

	// Read from NOMT (thread-safe, no lock needed)
	keyPath := addressToKeyPathWithNamespace(n.namespace, key)
	val, found, err := n.handle.StateDbGet(keyPath)
	if err != nil {
		return nil, fmt.Errorf("nomt read error for key %x: %w", key, err)
	}
	if !found {
		return nil, nil // key not found is not an error
	}
	return val, nil
}

// getNoLock retrieves a value without acquiring writerMu.RLock().
// MUST only be called when holding n.writerMu.Lock() or in single-threaded context.
func (n *NomtStateTrie) getNoLock(key []byte, hexKey string) ([]byte, error) {
	if entry, ok := n.wDirty[hexKey]; ok {
		return entry.value, nil
	}

	view := n.loadReadView()

	if view.dirty != nil {
		if entry, ok := view.dirty[hexKey]; ok {
			return entry.value, nil
		}
	}
	if view.committing != nil {
		if entry, ok := view.committing[hexKey]; ok {
			return entry.value, nil
		}
	}

	keyPath := addressToKeyPathWithNamespace(n.namespace, key)
	val, found, err := n.handle.StateDbGet(keyPath)
	if err != nil {
		return nil, fmt.Errorf("nomt read error for key %x: %w", key, err)
	}
	if !found {
		return nil, nil
	}
	return val, nil
}

// GetAll returns all key-value pairs by reading from the knownKeys registry.
// Each known key is fetched from NOMT individually.
// LOCK-FREE for dirty/committing access via atomic read view.
func (n *NomtStateTrie) GetAll() (map[string][]byte, error) {
	n.writerMu.RLock()
	wDirtySnapshot := make(map[string][]byte)
	for k, v := range n.wDirty {
		wDirtySnapshot[k] = v.originalKey
	}
	wDirtyValues := make(map[string][]byte)
	for k, v := range n.wDirty {
		wDirtyValues[k] = v.value
	}
	n.writerMu.RUnlock()

	// Atomic load — lock-free snapshot
	view := n.loadReadView()

	dirtySnapshot := make(map[string][]byte)
	if view.committing != nil {
		for hexKey, entry := range view.committing {
			dirtySnapshot[hexKey] = entry.value
		}
	}
	if view.dirty != nil {
		for hexKey, entry := range view.dirty {
			dirtySnapshot[hexKey] = entry.value
		}
	}

	// Merge dirty + knownKeys
	n.registry.mu.RLock()
	allHexKeys := make(map[string][]byte, len(n.registry.keys))
	for hexKey, origKey := range n.registry.keys {
		allHexKeys[hexKey] = origKey
	}
	n.registry.mu.RUnlock()

	// Also add keys from wDirty and view.dirty that bypass knownKeys tracking
	for hexKey, origKey := range wDirtySnapshot {
		allHexKeys[hexKey] = origKey
	}
	if view.dirty != nil {
		for hexKey, entry := range view.dirty {
			allHexKeys[hexKey] = entry.originalKey
		}
	}

	results := make(map[string][]byte, len(allHexKeys))

	for hexKey, origKey := range allHexKeys {
		// Check wDirty first
		if val, ok := wDirtyValues[hexKey]; ok {
			if len(val) > 0 {
				results[hexKey] = val
			}
			continue
		}
		// Check dirty first
		if val, ok := dirtySnapshot[hexKey]; ok {
			if len(val) > 0 {
				results[hexKey] = val
			}
			continue
		}
		// Read from NOMT
		keyPath := addressToKeyPathWithNamespace(n.namespace, origKey)
		val, found, err := n.handle.StateDbGet(keyPath)
		if err == nil && found && len(val) > 0 {
			results[hexKey] = val
		}
	}

	return results, nil
}

// Update sets the value for a key. Buffers in dirty map — O(1).
// PERFORMANCE FIX (May 2026): Old-value FFI read moved OUTSIDE writerMu.Lock().
// Previously, handle.Read() (50-200µs FFI call) was called under writer lock,
// blocking all concurrent Get() calls from 64 server workers. Now pre-fetched
// using lock-free readView + thread-safe handle.Read(), matching BatchUpdate() pattern.
func (n *NomtStateTrie) Update(key, value []byte) error {
	hexKey := hex.EncodeToString(key)
	keyPath := addressToKeyPathWithNamespace(n.namespace, key)

	// ═══════════════════════════════════════════════════════════════════════
	// Phase 1: PRE-FETCH old value OUTSIDE writerMu (NO lock contention)
	// handle.Read() is thread-safe. readView is lock-free atomic load (~1ns).
	// ═══════════════════════════════════════════════════════════════════════
	var prefetchedOldVal []byte
	var prefetchedLoaded bool

	// Quick check: if writer already loaded this key, skip prefetch entirely.
	// writerMu.RLock is cheap (~1ns) and doesn't block other readers.
	n.writerMu.RLock()
	alreadyLoaded := n.wOldLoaded[hexKey]
	// Also check if key is already in wDirty — if so, old value was captured
	// when the first Update() for this key ran, no need to prefetch again.
	_, alreadyDirty := n.wDirty[hexKey]
	n.writerMu.RUnlock()

	if !alreadyLoaded && !alreadyDirty {
		// Check committing from readView (lock-free, immutable snapshot)
		view := n.loadReadView()
		if view.committing != nil {
			if commEntry, ok := view.committing[hexKey]; ok {
				prefetchedOldVal = commEntry.value
				prefetchedLoaded = true
			}
		}
		if !prefetchedLoaded {
			// Thread-safe FFI read — NO lock held
			oldVal, found, err := n.handle.StateDbGet(keyPath)
			if err == nil && found && len(oldVal) > 0 {
				prefetchedOldVal = oldVal
			}
			prefetchedLoaded = true
		}
	}

	// ═══════════════════════════════════════════════════════════════════════
	// Phase 2: ACQUIRE writerMu and mutate dirty map (fast, no FFI under lock)
	// ═══════════════════════════════════════════════════════════════════════
	n.writerMu.Lock()

	// Apply prefetched old value (only if not already loaded by a concurrent Update)
	if prefetchedLoaded && !n.wOldLoaded[hexKey] {
		if len(prefetchedOldVal) > 0 {
			n.wOldValues[hexKey] = prefetchedOldVal
		}
		n.wOldLoaded[hexKey] = true
	}

	keyCopy := make([]byte, len(key))
	copy(keyCopy, key)

	n.wDirty[hexKey] = &nomtDirtyEntry{
		originalKey: keyCopy,
		keyPath:     keyPath,
		value:       value,
	}

	// Track key in knownKeys registry if not skipped
	skipRegistry := strings.HasPrefix(string(n.namespace), "smart_contract_storage") || string(n.namespace) == "transaction_state" || string(n.namespace) == "receipts"
	if !skipRegistry {
		n.registry.mu.Lock()
		if _, exists := n.registry.keys[hexKey]; !exists {
			n.registry.keys[hexKey] = keyCopy
			n.registry.pendingNew = append(n.registry.pendingNew, keyCopy)
			n.registryChanged = true
		}
		n.registry.mu.Unlock()
	}

	n.writerMu.Unlock()

	return nil
}

// BatchUpdate performs batch updates for multiple keys.
// Parallelizes old-value reads from NOMT, then applies updates to dirty map.
func (n *NomtStateTrie) BatchUpdate(keys, values [][]byte) error {
	if len(keys) != len(values) {
		return fmt.Errorf("NomtStateTrie: BatchUpdate keys/values length mismatch (%d vs %d)", len(keys), len(values))
	}
	if len(keys) == 0 {
		return nil
	}

	// CRITICAL CONCURRENCY FIX: Hold the write lock for the ENTIRE function
	// to prevent concurrent transaction groups from racing on Phase 1 reads vs Phase 2 writes.
	n.writerMu.Lock()
	defer n.writerMu.Unlock()

	count := len(keys)

	// Phase 1: PARALLEL — compute key paths + read old values from NOMT
	type batchEntry struct {
		hexKey      string
		originalKey []byte
		keyPath     [32]byte
		oldValue    []byte
		oldLoaded   bool
	}
	entries := make([]batchEntry, count)

	// Restore high-performance parallel reads (dynamic CPU-based workers)
	numWorkers := runtime.NumCPU()
	if numWorkers > 128 {
		numWorkers = 128 // Cap at 128 to fully utilize high-end servers
	}
	if count < numWorkers {
		numWorkers = count
	}
	chunkSize := (count + numWorkers - 1) / numWorkers

	var wg sync.WaitGroup
	for w := 0; w < numWorkers; w++ {
		start := w * chunkSize
		end := start + chunkSize
		if start >= count {
			break
		}
		if end > count {
			end = count
		}
		wg.Add(1)
		go func(s, e int) {
			defer wg.Done()
			for i := s; i < e; i++ {
				key := keys[i]
				keyCopy := make([]byte, len(key))
				copy(keyCopy, key)
				keyPath := addressToKeyPathWithNamespace(n.namespace, key)
				hexKey := hex.EncodeToString(key)

				// Use getNoLock to avoid deadlocking since the main goroutine holds writerMu.Lock()
				var oldVal []byte
				var loaded bool
				val, getErr := n.getNoLock(keyCopy, hexKey)
				if getErr == nil {
					loaded = true
					if len(val) > 0 {
						oldVal = val
					}
				}

				entries[i] = batchEntry{
					hexKey:      hexKey,
					originalKey: keyCopy,
					keyPath:     keyPath,
					oldValue:    oldVal,
					oldLoaded:   loaded,
				}
			}
		}(start, end)
	}
	wg.Wait()

	// Phase 2: SEQUENTIAL — update dirty map
	skipRegistry := strings.HasPrefix(string(n.namespace), "smart_contract_storage") || string(n.namespace) == "transaction_state" || string(n.namespace) == "receipts"

	if !skipRegistry {
		n.registry.mu.Lock()
	}

	for i := 0; i < count; i++ {
		e := &entries[i]

		if !n.wOldLoaded[e.hexKey] {
			if e.oldLoaded {
				if e.oldValue != nil {
					n.wOldValues[e.hexKey] = e.oldValue
				}
				n.wOldLoaded[e.hexKey] = true
			}
		}

		n.wDirty[e.hexKey] = &nomtDirtyEntry{
			originalKey: e.originalKey,
			keyPath:     e.keyPath,
			value:       values[i],
		}

		if !skipRegistry {
			if _, exists := n.registry.keys[e.hexKey]; !exists {
				n.registry.keys[e.hexKey] = e.originalKey
				n.registry.pendingNew = append(n.registry.pendingNew, e.originalKey)
				n.registryChanged = true
			}
		}
	}

	if !skipRegistry {
		n.registry.mu.Unlock()
	}

	return nil
}

// BatchUpdateWithCachedOldValues performs batch updates using pre-fetched old values
// from the caller's cache, completely eliminating DB reads.
func (n *NomtStateTrie) BatchUpdateWithCachedOldValues(keys, values, oldValues [][]byte) error {
	if len(keys) != len(values) {
		return fmt.Errorf("NomtStateTrie: BatchUpdateWithCachedOldValues keys/values mismatch (%d vs %d)", len(keys), len(values))
	}
	if oldValues != nil && len(keys) != len(oldValues) {
		return fmt.Errorf("NomtStateTrie: BatchUpdateWithCachedOldValues keys/oldValues mismatch (%d vs %d)", len(keys), len(oldValues))
	}
	if len(keys) == 0 {
		return nil
	}

	// CRITICAL CONCURRENCY FIX: Hold the write lock for the ENTIRE function
	// to prevent concurrent transaction groups from racing on Phase 1 reads vs Phase 2 writes.
	n.writerMu.Lock()
	defer n.writerMu.Unlock()

	count := len(keys)

	// Phase 1: PARALLEL — compute key paths + pre-fetch old values if missing.
	// Safety Fallback: Use n.Get(key) in parallel to ensure deterministic wOldValues.
	type batchEntry struct {
		hexKey      string
		originalKey []byte
		keyPath     [32]byte
		oldValue    []byte
		oldLoaded   bool
	}
	entries := make([]batchEntry, count)

	// Restore high-performance parallel workers (dynamic CPU-based workers)
	numWorkers := runtime.NumCPU()
	if numWorkers > 128 {
		numWorkers = 128 // Cap at 128 to fully utilize high-end servers
	}
	if count < numWorkers {
		numWorkers = count
	}
	chunkSize := (count + numWorkers - 1) / numWorkers

	var wg sync.WaitGroup
	for w := 0; w < numWorkers; w++ {
		start := w * chunkSize
		end := start + chunkSize
		if start >= count {
			break
		}
		if end > count {
			end = count
		}
		wg.Add(1)
		go func(s, e int) {
			defer wg.Done()
			for i := s; i < e; i++ {
				key := keys[i]
				keyCopy := make([]byte, len(key))
				copy(keyCopy, key)

				var oldValue []byte
				var oldLoaded bool

				// If the caller provided the cached old value, use it.
				// Otherwise, fall back to direct concurrent lookup.
				if oldValues != nil && i < len(oldValues) && len(oldValues[i]) > 0 {
					oldValue = oldValues[i]
					oldLoaded = true
				} else {
					// Use getNoLock to avoid deadlocking since the main goroutine holds writerMu.Lock()
					val, getErr := n.getNoLock(keyCopy, hex.EncodeToString(key))
					if getErr == nil {
						oldLoaded = true
						if len(val) > 0 {
							oldValue = val
						}
					}
				}

				entries[i] = batchEntry{
					hexKey:      hex.EncodeToString(key),
					originalKey: keyCopy,
					keyPath:     addressToKeyPathWithNamespace(n.namespace, key),
					oldValue:    oldValue,
					oldLoaded:   oldLoaded,
				}
			}
		}(start, end)
	}
	wg.Wait()

	// Phase 2: SEQUENTIAL — update dirty map + inject old values
	skipRegistry := strings.HasPrefix(string(n.namespace), "smart_contract_storage") || string(n.namespace) == "transaction_state" || string(n.namespace) == "receipts"

	if !skipRegistry {
		n.registry.mu.Lock()
	}

	for i := 0; i < count; i++ {
		e := &entries[i]

		if !n.wOldLoaded[e.hexKey] {
			if e.oldLoaded {
				if e.oldValue != nil {
					n.wOldValues[e.hexKey] = e.oldValue
				}
				n.wOldLoaded[e.hexKey] = true
			}
		}

		n.wDirty[e.hexKey] = &nomtDirtyEntry{
			originalKey: e.originalKey,
			keyPath:     e.keyPath,
			value:       values[i],
		}

		if !skipRegistry {
			if _, exists := n.registry.keys[e.hexKey]; !exists {
				n.registry.keys[e.hexKey] = e.originalKey
				n.registry.pendingNew = append(n.registry.pendingNew, e.originalKey)
				n.registryChanged = true
			}
		}
	}

	if !skipRegistry {
		n.registry.mu.Unlock()
	}

	return nil
}

// getOrCreateSession ensures a session exists thread-safely.
// LOCK-FREE FAST PATH: Ensures PreWarm doesn't stall server workers
// when an async CommitPayload is performing slow disk I/O.
func (n *NomtStateTrie) getOrCreateSession() *nomt_ffi.Session {
	// Fast path check
	n.sessionMu.Lock()
	if n.activeSession != nil {
		s := n.activeSession
		n.sessionMu.Unlock()
		return s
	}
	n.sessionMu.Unlock()

	// Slow path: serialize initialization to prevent concurrent BeginSession FFI calls
	n.sessionInitMu.Lock()
	defer n.sessionInitMu.Unlock()

	n.sessionMu.Lock()
	if n.activeSession != nil {
		s := n.activeSession
		n.sessionMu.Unlock()
		return s
	}
	fs := n.pendingFinishedSession
	n.pendingFinishedSession = nil
	changes := n.pendingChangelog
	blockNum := n.pendingChangelogBlock
	n.pendingChangelog = nil
	n.pendingPreImages = nil
	n.pendingChangelogBlock = 0
	n.sessionMu.Unlock()

	// Perform slow FFI operations OUTSIDE sessionMu to avoid blocking the fast path
	if fs != nil || len(changes) > 0 {
		startDrain := time.Now()
		logger.Info("⏳ [NOMT-SYNC-DRAIN] Draining pendingFinishedSession synchronously before BeginSession (namespace=%s)", string(n.namespace))

		if fs != nil {
			n.handle.LockCommitPayload()
			err := commitFinishedSession(fs, n.handle)
			n.handle.UnlockCommitPayload()
			if err != nil {
				logger.Error("❌ [NOMT-SYNC-DRAIN] Failed to drain pendingFinishedSession (namespace=%s): %v", string(n.namespace), err)
				// Same fail-stop as CommitAsync: carrying on would clear the committing overlay below as if the data were durable.
				onAsyncPersistenceFailure(string(n.namespace), blockNum, err)
			} else if string(n.namespace) == "account_state" && blockNum > 0 {
				storage.UpdateLastNomtCommittedBlock(blockNum)
			}
		}

		if n.changelogDB != nil && len(changes) > 0 {
			if err := n.changelogDB.WriteBlockChanges(blockNum, changes); err != nil {
				logger.Error("❌ [NOMT-SYNC-DRAIN] Failed to write changelog (namespace=%s): %v", string(n.namespace), err)
				onAsyncPersistenceFailure(string(n.namespace), blockNum, err)
			}
		}

		logger.Info("✅ [NOMT-SYNC-DRAIN] Successfully drained pendingFinishedSession in %v (namespace=%s)", time.Since(startDrain), string(n.namespace))

		// Clear committing from readView since data is now on disk
		n.writerMu.Lock()
		view := n.loadReadView()
		n.publishReadView(view.dirty, nil, view.rootHash)
		n.writerMu.Unlock()
	}

	newSession := nomt_ffi.BeginSession(n.handle)

	n.sessionMu.Lock()
	n.activeSession = newSession
	n.sessionMu.Unlock()

	return newSession
}

func (n *NomtStateTrie) PreWarm(keys [][]byte) {
	// PreWarm is a no-op for NomtStateTrie.
	// We read directly from the handle in parallel during BatchUpdate,
	// which sufficiently warms up the page cache.
	// Bypassing PreWarm prevents session leaks on copies created for PreloadAccounts,
	// which caused deadlocks during CloseForSnapshot().
}

// Hash returns the current root hash.
// LOCK-FREE: reads from atomic readView.
func (n *NomtStateTrie) Hash() e_common.Hash {
	return n.loadReadView().rootHash
}

// RealignRoot updates the in-memory root hash to match the C++ NOMT engine's
// authoritative state after a DB fast-forward (e.g., P2P block sync via
// HandleSyncBlocksRequest). This is O(1) — no FFI calls, no file I/O.
//
// WHEN TO USE: After NOMT C++ has been updated via ApplyNomtReplicationBatches
// or direct CommitPayload, and Go's readView.rootHash is stale.
//
// WHEN NOT TO USE: During normal consensus execution — Commit() already
// updates rootHash atomically.
//
// FORK-SAFETY: This ONLY updates the in-memory view. It does NOT modify
// the C++ NOMT state. If the expectedRoot doesn't match the actual C++ handle
// root, subsequent Commit() calls will compute the correct root from dirty state.
func (n *NomtStateTrie) RealignRoot(expectedRoot e_common.Hash) {
	n.writerMu.Lock()
	view := n.loadReadView()
	oldRoot := view.rootHash
	n.publishReadView(view.dirty, view.committing, expectedRoot)
	n.writerMu.Unlock()
	if oldRoot != expectedRoot {
		logger.Info("🔧 [NOMT-REALIGN] namespace=%s, root %s → %s",
			string(n.namespace), oldRoot.Hex()[:18], expectedRoot.Hex()[:18])
	}
}

// AlignWithExpectedRoot verifies if the C++ NOMT Merkle root matches the expected root hash.
// If it does not match, it resets the database, reads all keys/values from storage/changelog,
// inserts them, and commits the state to align the C++ engine root with the consensus root.
func (n *NomtStateTrie) AlignWithExpectedRoot(storage storage.Storage, expectedRoot e_common.Hash, blockNumber uint64) error {
	rootMatches := func(r, expected e_common.Hash) bool {
		return r == expected ||
			(expected == EmptyRootHash && r == (e_common.Hash{})) ||
			(expected == (e_common.Hash{}) && r == EmptyRootHash)
	}

	nomtRootBytes, err := n.handle.Root()
	var currentRoot e_common.Hash
	if err == nil {
		currentRoot = e_common.BytesToHash(nomtRootBytes[:])
	}

	if rootMatches(currentRoot, expectedRoot) {
		// Roots are already aligned. Just ensure Go's readView matches expectedRoot.
		n.RealignRoot(expectedRoot)
		return nil
	}

	logger.Warn("🔧 [NOMT-ALIGN-REBUILD] NOMT C++ root %s != expected %s. Rebuilding NOMT trie from storage for namespace %s...",
		currentRoot.Hex()[:18], expectedRoot.Hex()[:18], string(n.namespace))

	// Detach changelogDB during alignment so recovery commits never write back into block 0 history.
	savedChangelog := n.changelogDB
	savedCommitBlock := n.currentCommitBlock
	n.changelogDB = nil
	n.currentCommitBlock = 0
	defer func() {
		n.changelogDB = savedChangelog
		n.currentCommitBlock = savedCommitBlock
	}()

	// Snapshot knownKeys before any session/reset so untouched Genesis/Snapshot keys can be preserved.
	reg := getSharedRegistry(n.handle.GetPath(), string(n.namespace))
	reg.mu.RLock()
	knownKeys := make(map[string][]byte, len(reg.keys))
	for hexKey, origKey := range reg.keys {
		knownKeys[hexKey] = origKey
	}
	reg.mu.RUnlock()

	n.registry.mu.RLock()
	for hexKey, origKey := range n.registry.keys {
		knownKeys[hexKey] = origKey
	}
	n.registry.mu.RUnlock()

	readUntouchedKeys := func(skip map[string]struct{}) (extra [][2][]byte, fromStorage int, fromHandle int) {
		for hexKey, origKey := range knownKeys {
			if _, seen := skip[hexKey]; seen {
				continue
			}
			var val []byte
			var readErr error
			if storage != nil {
				storageKey := append([]byte("nomt:"), origKey...)
				val, readErr = storage.Get(storageKey)
			} else {
				readErr = fmt.Errorf("storage is nil")
			}

			if readErr == nil && len(val) > 0 {
				extra = append(extra, [2][]byte{origKey, val})
				fromStorage++
			} else {
				keyPath := addressToKeyPathWithNamespace(n.namespace, origKey)
				val, found, handleErr := n.handle.StateDbGet(keyPath)
				if handleErr == nil && found && len(val) > 0 {
					extra = append(extra, [2][]byte{origKey, val})
					fromHandle++
				}
			}
		}
		return extra, fromStorage, fromHandle
	}

	abortAndClearSessions := func() {
		// Lock session creation to prevent concurrent BeginSession FFI calls during reset/rollback,
		// and abort any active/pending sessions bound to the handle.
		n.sessionInitMu.Lock()
		n.sessionMu.Lock()
		if n.activeSession != nil {
			logger.Warn("⚠️ [NomtStateTrie] Aborting active session before align rebuild for namespace=%s", string(n.namespace))
			n.activeSession.Abort()
			n.activeSession = nil
		}

		fsToAbort := n.pendingFinishedSession
		n.pendingFinishedSession = nil
		n.pendingChangelog = nil
		n.pendingPreImages = nil
		n.pendingChangelogBlock = 0
		n.sessionMu.Unlock()

		if fsToAbort != nil {
			logger.Warn("⚠️ [NomtStateTrie] Aborting finished session before align rebuild for namespace=%s", string(n.namespace))
			// CRITICAL DOUBLE FREE FIX: Acquire LockCommitPayload before aborting finished session.
			n.handle.LockCommitPayload()
			fsToAbort.Abort()
			n.handle.UnlockCommitPayload()
		}
		n.sessionInitMu.Unlock()
	}

	clearWriterState := func(publishEmpty bool) {
		n.writerMu.Lock()
		n.wDirty = make(map[string]*nomtDirtyEntry)
		n.wOldValues = make(map[string][]byte)
		n.wOldLoaded = make(map[string]bool)
		n.pendingChangelog = nil
		n.pendingChangelogBlock = 0
		n.pendingCommittingMap = nil
		if publishEmpty {
			n.readView.Store(&nomtReadView{
				dirty:      make(map[string]*nomtDirtyEntry),
				committing: nil,
				rootHash:   e_common.Hash{},
			})
		}
		n.writerMu.Unlock()
	}

	// 1. Retrieve keys/values from historical changelogDB first when available.
	var kvs [][2][]byte
	var retrievedFromChangelog bool
	changelogSeen := make(map[string]struct{})

	if savedChangelog != nil {
		addresses, err := savedChangelog.GetAllUniqueAddresses()
		if err == nil && len(addresses) > 0 {
			for _, addr := range addresses {
				changelogSeen[hex.EncodeToString(addr)] = struct{}{}
				val, err := savedChangelog.GetStateAt(addr, blockNumber)
				if err == nil {
					kvs = append(kvs, [2][]byte{addr, val})
				} else {
					kvs = append(kvs, [2][]byte{addr, nil})
				}
			}
			if len(kvs) > 0 {
				retrievedFromChangelog = true
				logger.Info("🔧 [NOMT-ALIGN-REBUILD] Retrieved %d keys/values from StateChangelogDB for block #%d to align namespace %s", len(kvs), blockNumber, string(n.namespace))
			}
		}
	}

	// 1b. If retrieved from changelog, try IN-PLACE rollback FIRST so untouched Genesis/Snapshot keys survive!
	if retrievedFromChangelog {
		abortAndClearSessions()
		clearWriterState(false)

		keys := make([][]byte, len(kvs))
		values := make([][]byte, len(kvs))
		for i, kv := range kvs {
			keys[i] = kv[0]
			values[i] = kv[1]
		}
		if err := n.BatchUpdate(keys, values); err != nil {
			return fmt.Errorf("failed to batch update in-place rollback: %w", err)
		}
		newRoot, _, _, err := n.Commit(true)
		if err != nil {
			return fmt.Errorf("failed to commit in-place rollback: %w", err)
		}
		if err := n.CommitPayload(); err != nil {
			return fmt.Errorf("failed to commit payload for in-place rollback: %w", err)
		}

		if rootMatches(newRoot, expectedRoot) {
			n.registry.mu.Lock()
			if n.registry.keys == nil {
				n.registry.keys = make(map[string][]byte)
			}
			for _, kv := range kvs {
				hexKey := hex.EncodeToString(kv[0])
				if len(kv[1]) == 0 {
					delete(n.registry.keys, hexKey)
				} else {
					keyCopy := make([]byte, len(kv[0]))
					copy(keyCopy, kv[0])
					n.registry.keys[hexKey] = keyCopy
				}
			}
			n.registry.mu.Unlock()
			n.registryChanged = true
			n.persistRegistryFullRewrite()
			n.commitWg.Wait()

			if newRoot != expectedRoot {
				n.RealignRoot(expectedRoot)
			}
			logger.Info("✅ [NOMT-ALIGN-REBUILD] In-place changelog rollback aligned namespace %s to root %s",
				string(n.namespace), expectedRoot.Hex()[:18])
			return nil
		}

		if string(n.namespace) == SharedContractStorageNamespace {
			logger.Error("🚨 [NOMT-ALIGN-REBUILD] CRITICAL: In-place SC root %s differs from expected root %s!",
				newRoot.Hex()[:18], expectedRoot.Hex()[:18])
			return fmt.Errorf("rebuilt root mismatch: got %s, expected %s", newRoot.Hex(), expectedRoot.Hex())
		}

		logger.Warn("⚠️ [NOMT-ALIGN-REBUILD] In-place rollback root %s != expected %s for namespace %s; falling back to reset rebuild...",
			newRoot.Hex()[:18], expectedRoot.Hex()[:18], string(n.namespace))
	}

	// Snapshot untouched pre-changelog keys before ResetNomtHandle wipes the handle,
	// so Pass 3 can apply them if pure-changelog Pass 2 still does not match expectedRoot.
	var extra [][2][]byte
	if retrievedFromChangelog {
		var fromStorage, fromHandle int
		extra, fromStorage, fromHandle = readUntouchedKeys(changelogSeen)
		if len(extra) > 0 {
			logger.Info("🔧 [NOMT-ALIGN-REBUILD] Snapshotted %d untouched pre-changelog keys (storage=%d, handle=%d) before ResetNomtHandle",
				len(extra), fromStorage, fromHandle)
		}
	} else {
		// Fallback to legacy retrieval from registry + storage/handle (when changelog is disabled or empty)
		var readFromStorageCount, readFromHandleCount int
		kvs, readFromStorageCount, readFromHandleCount = readUntouchedKeys(nil)

		if len(kvs) == 0 && storage != nil {
			var scanErr error
			kvs, scanErr = storage.PrefixScan([]byte("nomt:"))
			if scanErr != nil {
				return fmt.Errorf("failed to scan keys from storage: %w", scanErr)
			}
			if len(kvs) > 0 {
				logger.Info("🔧 [NOMT-ALIGN-REBUILD] Retrieved %d keys/values from storage PrefixScan for namespace %s", len(kvs), string(n.namespace))
			}
		} else {
			logger.Info("🔧 [NOMT-ALIGN-REBUILD] Retrieved %d keys/values (storage=%d, handle=%d) for rebuilding namespace %s",
				len(kvs), readFromStorageCount, readFromHandleCount, string(n.namespace))
		}
	}

	// Keep only non-empty entries when rebuilding a freshly wiped NOMT instance.
	nonEmptyKvs := make([][2][]byte, 0, len(kvs))
	for _, kv := range kvs {
		if len(kv[1]) > 0 {
			nonEmptyKvs = append(nonEmptyKvs, kv)
		}
	}

	abortAndClearSessions()

	// 2. Reset the NOMT handle (closes, wipes, and reopens). Shared contract storage cannot be wiped here.
	if string(n.namespace) != SharedContractStorageNamespace {
		newHandle, err := ResetNomtHandle(string(n.namespace))
		if err != nil {
			return fmt.Errorf("failed to reset NOMT handle: %w", err)
		}
		n.handle = newHandle
	}

	// 3. Reset internal trie state and rebuild registry solely from non-empty Pass 2 keys.
	clearWriterState(true)
	n.registry.mu.Lock()
	n.registry.keys = make(map[string][]byte, len(nonEmptyKvs))
	for _, kv := range nonEmptyKvs {
		keyCopy := make([]byte, len(kv[0]))
		copy(keyCopy, kv[0])
		n.registry.keys[hex.EncodeToString(kv[0])] = keyCopy
	}
	n.registry.mu.Unlock()
	n.registryChanged = true

	// 4. Save registry to file (removes stale file if empty).
	n.persistRegistryFullRewrite()
	n.commitWg.Wait()

	applyExtraPass3 := func() (e_common.Hash, bool, error) {
		nonEmptyExtra := make([][2][]byte, 0, len(extra))
		for _, kv := range extra {
			if len(kv[1]) > 0 {
				nonEmptyExtra = append(nonEmptyExtra, kv)
			}
		}
		if len(nonEmptyExtra) == 0 {
			return e_common.Hash{}, false, nil
		}
		n.registry.mu.Lock()
		for _, kv := range nonEmptyExtra {
			keyCopy := make([]byte, len(kv[0]))
			copy(keyCopy, kv[0])
			n.registry.keys[hex.EncodeToString(kv[0])] = keyCopy
		}
		n.registry.mu.Unlock()
		n.registryChanged = true
		n.persistRegistryFullRewrite()
		n.commitWg.Wait()

		keys := make([][]byte, len(nonEmptyExtra))
		values := make([][]byte, len(nonEmptyExtra))
		for i, kv := range nonEmptyExtra {
			keys[i] = kv[0]
			values[i] = kv[1]
		}
		if err := n.BatchUpdate(keys, values); err != nil {
			return e_common.Hash{}, true, fmt.Errorf("failed to batch update untouched keys in rebuilt trie: %w", err)
		}
		extraRoot, _, _, err := n.Commit(true)
		if err != nil {
			return e_common.Hash{}, true, fmt.Errorf("failed to commit untouched keys in rebuilt trie: %w", err)
		}
		if err := n.CommitPayload(); err != nil {
			return e_common.Hash{}, true, fmt.Errorf("failed to commit payload for untouched keys in rebuilt trie: %w", err)
		}
		return extraRoot, true, nil
	}

	// 5. Pass 2: Populate non-empty keys/values (pure changelog when retrievedFromChangelog=true) into NOMT.
	var rebuiltRoot e_common.Hash
	hasRebuiltKeys := false
	if len(nonEmptyKvs) > 0 {
		keys := make([][]byte, len(nonEmptyKvs))
		values := make([][]byte, len(nonEmptyKvs))
		for i, kv := range nonEmptyKvs {
			keys[i] = kv[0]
			values[i] = kv[1]
		}

		if err := n.BatchUpdate(keys, values); err != nil {
			return fmt.Errorf("failed to batch update in rebuilt trie: %w", err)
		}

		newRoot, _, _, err := n.Commit(true)
		if err != nil {
			return fmt.Errorf("failed to commit rebuilt trie: %w", err)
		}

		if err := n.CommitPayload(); err != nil {
			return fmt.Errorf("failed to commit payload for rebuilt trie: %w", err)
		}
		rebuiltRoot = newRoot
		hasRebuiltKeys = true
	}

	if !rootMatches(rebuiltRoot, expectedRoot) && retrievedFromChangelog && len(extra) > 0 {
		extraRoot, applied, err := applyExtraPass3()
		if err != nil {
			return err
		}
		if applied {
			rebuiltRoot = extraRoot
			hasRebuiltKeys = true
		}
	}

	if hasRebuiltKeys {
		if !rootMatches(rebuiltRoot, expectedRoot) {
			logger.Error("🚨 [NOMT-ALIGN-REBUILD] CRITICAL: Rebuilt NOMT root %s still differs from expected root %s!",
				rebuiltRoot.Hex()[:18], expectedRoot.Hex()[:18])
			return fmt.Errorf("rebuilt root mismatch: got %s, expected %s", rebuiltRoot.Hex(), expectedRoot.Hex())
		}
		if rebuiltRoot != expectedRoot {
			n.RealignRoot(expectedRoot)
		}
		logger.Info("✅ [NOMT-ALIGN-REBUILD] Rebuilt NOMT successfully aligned to expected root: %s", expectedRoot.Hex()[:18])
	} else {
		// Empty database
		if !rootMatches(e_common.Hash{}, expectedRoot) {
			return fmt.Errorf("expected non-empty root %s but storage has 0 keys", expectedRoot.Hex())
		}
		n.RealignRoot(expectedRoot)
		logger.Info("✅ [NOMT-ALIGN-REBUILD] Wiped NOMT successfully aligned to empty root")
	}

	return nil
}

// Commit finalizes changes: writes all dirty entries to NOMT via batch session.
// Returns (rootHash, nil, nil, nil) — NOMT handles its own node management internally.
//
// ═══════════════════════════════════════════════════════════════════════════════
// ATOMIC POINTER SWAP COMMIT (3-Phase Lock-Free Architecture)
//
// Phase 1 (writerMu, ~microseconds): Snapshot wDirty → frozen copy, publish
//
//	readView with committing = frozen, clear wDirty. Grab session reference.
//
// Phase 2 (NO LOCK, ~milliseconds-seconds): Expensive FFI operations:
//
//	RecordRead, BatchWrite, session.Finish. Readers are NEVER blocked.
//
// Phase 3 (writerMu, ~microseconds): Update rootHash, publish final readView,
//
//	clear committing, store session state.
//
// This eliminates the pipeline stall where Commit() held n.mu.Lock() during
// slow FFI operations, blocking all 64 server workers via Get() → RLock().
// ═══════════════════════════════════════════════════════════════════════════════
func (n *NomtStateTrie) Commit(collectLeaf bool) (e_common.Hash, *node.NodeSet, [][]byte, error) {
	n.writerMu.Lock()

	if len(n.wDirty) == 0 {
		rootHash := n.loadReadView().rootHash
		n.writerMu.Unlock()
		return rootHash, nil, nil, nil
	}

	committingSnapshot := n.wDirty
	oldValuesSnapshot := n.wOldValues
	n.wDirty = make(map[string]*nomtDirtyEntry)
	n.wOldValues = make(map[string][]byte)
	n.wOldLoaded = make(map[string]bool)

	currentRoot := n.loadReadView().rootHash
	n.publishReadView(
		make(map[string]*nomtDirtyEntry),
		committingSnapshot,
		currentRoot,
	)

	n.writerMu.Unlock()

	dirtyCount := len(committingSnapshot)
	writes := make([][32]byte, 0, dirtyCount)
	writeVals := make([][]byte, 0, dirtyCount)
	replicationBatch := make([][2][]byte, 0, dirtyCount)

	sortedDirtyKeys := make([]string, 0, dirtyCount)
	for hexKey := range committingSnapshot {
		sortedDirtyKeys = append(sortedDirtyKeys, hexKey)
	}
	sort.Strings(sortedDirtyKeys)

	reads := make([][32]byte, 0, dirtyCount)
	readVals := make([][]byte, 0, dirtyCount)

	for _, hexKey := range sortedDirtyKeys {
		entry := committingSnapshot[hexKey]
		writes = append(writes, entry.keyPath)
		writeVals = append(writeVals, entry.value)

		// Prepend "nomt:" prefix to original key for replication/SyncOnly node routing
		nomtKey := make([]byte, 5+len(entry.originalKey))
		copy(nomtKey[:5], "nomt:")
		copy(nomtKey[5:], entry.originalKey)
		replicationBatch = append(replicationBatch, [2][]byte{nomtKey, entry.value})

		if oldVal, ok := oldValuesSnapshot[hexKey]; ok {
			reads = append(reads, entry.keyPath)
			readVals = append(readVals, oldVal)
		}
	}

	// Wait for any in-flight background commit (CommitAsync) to finish persisting
	// before opening a new NOMT write session. NOMT panics (self.secondary_staging.is_none())
	// if a new session finishes while secondary_staging is still being committed by beatree.
	n.commitWg.Wait()

	t0 := time.Now()
	session := nomt_ffi.BeginSession(n.handle)
	if session == nil {
		return currentRoot, nil, nil, fmt.Errorf("NomtStateTrie: BeginSession failed")
	}
	tBegin := time.Since(t0)
	tRead := time.Duration(0)
	tWrite := time.Duration(0)

	if len(reads) > 0 {
		tReadStart := time.Now()
		if err := session.BatchRecordRead(reads, readVals); err != nil {
			session.Abort()
			return currentRoot, nil, nil, fmt.Errorf("NomtStateTrie: BatchRecordRead failed: %w", err)
		}
		tRead = time.Since(tReadStart)
	}

	if len(writes) > 0 {
		tWriteStart := time.Now()
		if err := session.BatchWrite(writes, writeVals); err != nil {
			session.Abort()
			return currentRoot, nil, nil, fmt.Errorf("NomtStateTrie: BatchWrite failed: %w", err)
		}
		tWrite = time.Since(tWriteStart)
	}

	tFinishStart := time.Now()
	newRoot, finishedSession, err := session.Finish(n.handle)
	if err != nil {
		return currentRoot, nil, nil, fmt.Errorf("NomtStateTrie: session.Finish failed: %w", err)
	}
	tFinish := time.Since(tFinishStart)

	if tFinish > 10*time.Millisecond {
		logger.Info("[NOMT-COMMIT-PERF] slow commit: dirty=%d | BeginSession=%v | BatchRecordRead=%v | BatchWrite=%v | Finish=%v", dirtyCount, tBegin, tRead, tWrite, tFinish)
	}

	// Periodically surface NOMT's own internal diagnostics (page cache hit rate,
	// avg page/value fetch time, hashtable occupancy) instead of only inferring
	// NOMT behavior from Go/Rust wall-clock wrappers. Gated to every 5 blocks
	// per namespace to keep this cheap-but-non-zero FFI call off the hot path.
	if n.currentCommitBlock%5 == 0 {
		if stats, statsErr := n.handle.Stats(); statsErr == nil {
			logger.Info("[NOMT-STATS] namespace=%s block=%d pageRequests=%d pageCacheMissRate=%.2f%% pageFetchAvg=%v valueFetchAvg=%v htOccupancy=%.4f%% (occupied=%d/cap=%d)",
				string(n.namespace), n.currentCommitBlock,
				stats.PageRequests, stats.PageCacheMissRate()*100,
				time.Duration(stats.PageFetchTimeNs), time.Duration(stats.ValueFetchTimeNs),
				stats.HTOccupancyRate()*100, stats.HTOccupied, stats.HTCapacity)
		}
	}

	newRootHash := e_common.BytesToHash(newRoot[:])

	n.sessionMu.Lock()
	if n.pendingFinishedSession != nil {
		logger.Warn("⚠️ [NomtStateTrie] Overwriting non-nil pendingFinishedSession (namespace=%s)", string(n.namespace))
		n.pendingFinishedSession.Abort()
	}
	n.pendingFinishedSession = finishedSession

	if n.changelogDB != nil {
		var changes []state_changelog.StateChange
		for _, hexKey := range sortedDirtyKeys {
			entry := committingSnapshot[hexKey]
			oldVal := oldValuesSnapshot[hexKey]
			changes = append(changes, state_changelog.StateChange{
				Key:      entry.originalKey,
				OldValue: oldVal,
				NewValue: entry.value,
			})
		}
		n.pendingChangelog = changes
	} else if string(n.namespace) == "account_state" || string(n.namespace) == "stake_db" {
		preImages := make([][2][]byte, 0, len(sortedDirtyKeys))
		for _, hexKey := range sortedDirtyKeys {
			entry := committingSnapshot[hexKey]
			origKeyCopy := append([]byte(nil), entry.originalKey...)
			var oldValCopy []byte
			if oldVal, ok := oldValuesSnapshot[hexKey]; ok && len(oldVal) > 0 {
				oldValCopy = append([]byte(nil), oldVal...)
			}
			preImages = append(preImages, [2][]byte{origKeyCopy, oldValCopy})
		}
		if len(n.pendingPreImages) == 0 {
			n.pendingPreImages = preImages
		} else {
			seen := make(map[string]struct{}, len(n.pendingPreImages))
			for _, kv := range n.pendingPreImages {
				seen[string(kv[0])] = struct{}{}
			}
			for _, kv := range preImages {
				if _, ok := seen[string(kv[0])]; !ok {
					seen[string(kv[0])] = struct{}{}
					n.pendingPreImages = append(n.pendingPreImages, kv)
				}
			}
		}
	}
	n.pendingChangelogBlock = n.currentCommitBlock
	n.sessionMu.Unlock()

	n.writerMu.Lock()
	n.publishReadView(
		make(map[string]*nomtDirtyEntry),
		committingSnapshot, // keep in readView until asynchronously committed
		newRootHash,
	)
	n.lastCommitBatch = replicationBatch

	if n.registryChanged {
		n.updateRegistryCache()
		n.persistRegistryToFile()
		n.registryChanged = false
	}
	n.writerMu.Unlock()

	return newRootHash, nil, nil, nil
}

// Close shuts down this trie's pending work.
//
// BUG FOUND LIVE (2026-09-10, see note/consensus_local_dag_trust_gap_design_2026-09.md
// mục 9): this used to Abort() n.pendingFinishedSession unconditionally, discarding it
// instead of persisting it. Commit() computes and returns a block's new root
// SYNCHRONOUSLY (that's what ends up in the block header), but only stages the actual
// disk write in n.pendingFinishedSession -- the real FFI CommitPayload only happens
// lazily, drained by the NEXT block's Commit() call (see getOrCreateSession()'s
// "NOMT-SYNC-DRAIN" step) or by an explicit n.CommitPayload() call. For the LAST block
// processed before any shutdown, there is no "next block" to trigger that drain.
// WaitForPersistence()'s WaitCommitPayload() doesn't help either -- it only waits on
// commitWg for commits already handed to an async goroutine, and a never-drained
// pendingFinishedSession was never handed off in the first place. Net effect: the very
// last block's real NOMT persistence could be silently thrown away on every shutdown
// (clean or not), while its header (already written via a separate, synchronous path)
// still claims the root as if it had been committed -- producing exactly the
// "NOMT account_state root MISMATCH ... state is corrupted" startup-integrity failure
// this was found investigating. Fix: drain (persist) it via the same CommitPayload()
// method every other call site in this codebase already uses for this, instead of
// discarding it. Called before taking sessionMu -- CommitPayload() takes it internally
// (sync.Mutex is not reentrant) and does its own slow FFI work without holding it.
func (n *NomtStateTrie) Close() {
	if err := n.CommitPayload(); err != nil {
		logger.Error("🚨 [NomtStateTrie] Close: failed to drain pendingFinishedSession before close (namespace=%s): %v -- data since the last successful commit may be lost", string(n.namespace), err)
	}

	n.sessionMu.Lock()
	defer n.sessionMu.Unlock()

	if n.activeSession != nil {
		n.activeSession.Abort()
		n.activeSession = nil
	}
	n.pendingChangelog = nil
	n.pendingPreImages = nil
	n.pendingCommittingMap = nil
}

// AbortPending throws away everything this trie holds that was staged but never persisted: the active
// session and the finished-but-unpersisted session (with its changelog), releasing their claim on the
// shared NOMT handle. It is for a trie whose state is being DISCARDED (a speculative execution that lost a
// parent-hash conflict). Unlike Close it does NOT persist the pending session: persisting a discarded
// speculative state would write data that never became part of the chain.
//
// Without this, the discarded trie's FinishedSession keeps handle.activeCount > 0 forever, and the next
// BeginSession on the handle (the sequential re-execution of the same block) waits for it eternally.
func (n *NomtStateTrie) AbortPending() {
	n.sessionMu.Lock()
	active := n.activeSession
	n.activeSession = nil
	fs := n.pendingFinishedSession
	n.pendingFinishedSession = nil
	n.pendingChangelog = nil
	n.pendingPreImages = nil
	n.pendingChangelogBlock = 0
	n.pendingCommittingMap = nil
	ticket := n.pendingCommitTicket
	n.pendingCommitTicket = nil
	n.sessionMu.Unlock()

	if ticket == nil {
		if cur := n.loadReadView(); cur != nil && cur.commitTicket != nil {
			ticket = cur.commitTicket
		}
	}
	if ticket != nil {
		ticket.SetState(NomtPersistenceFailed)
	}

	if active != nil {
		active.Abort()
	}
	if fs != nil {
		// Same rule as the reset path: hold LockCommitPayload so an async CommitPayload cannot race the abort
		// on the same session pointer (double free).
		n.handle.LockCommitPayload()
		fs.Abort()
		n.handle.UnlockCommitPayload()
	}

	var handleRoot e_common.Hash
	if n.handle != nil {
		if rb, err := n.handle.Root(); err == nil {
			handleRoot = e_common.BytesToHash(rb[:])
		}
	}
	n.writerMu.Lock()
	n.wDirty = make(map[string]*nomtDirtyEntry)
	n.wOldValues = make(map[string][]byte)
	n.wOldLoaded = make(map[string]bool)
	n.lastCommitBatch = nil
	n.pendingCommittingMap = nil
	n.registryChanged = false
	n.publishReadView(make(map[string]*nomtDirtyEntry), nil, handleRoot, ticket)
	n.writerMu.Unlock()
}

// HasUnbatchedChanges reports whether the trie has writes that have not yet been handed to a NOMT session
// (i.e. are still in the live dirty map). Unlike HasUncommittedChanges it is FALSE once the writes were
// batched by CommitBatchRaw, even though their data stays visible in the read view until the session is
// persisted. Callers deciding "does this trie still need to be committed?" in the batched flow must use this
// one: HasUncommittedChanges stays true until the asynchronous persist lands, which sent CommitAllStorage down
// the copy-and-recommit path (empty replication batch for SyncOnly nodes, pending session never extracted).
func (n *NomtStateTrie) HasUnbatchedChanges() bool {
	n.writerMu.RLock()
	defer n.writerMu.RUnlock()
	return len(n.wDirty) > 0
}

func (n *NomtStateTrie) HasUncommittedChanges() bool {
	n.writerMu.RLock()
	hasWDirty := len(n.wDirty) > 0
	n.writerMu.RUnlock()

	if hasWDirty {
		return true
	}

	view := n.loadReadView()
	return len(view.dirty) > 0 || len(view.committing) > 0
}

func (n *NomtStateTrie) Copy() StateTrie {
	view := n.loadReadView()

	newDirty := make(map[string]*nomtDirtyEntry, len(view.dirty))
	if view.dirty != nil {
		for k, v := range view.dirty {
			newDirty[k] = v
		}
	}
	newCommitting := make(map[string]*nomtDirtyEntry)
	if view.committing != nil {
		for k, v := range view.committing {
			newCommitting[k] = v
		}
	}

	n.writerMu.Lock()
	newOldValues := make(map[string][]byte, len(n.wOldValues))
	for k, v := range n.wOldValues {
		newOldValues[k] = v
	}
	newOldLoaded := make(map[string]bool, len(n.wOldLoaded))
	for k, v := range n.wOldLoaded {
		newOldLoaded[k] = v
	}
	lockedChangelogDB := n.changelogDB
	n.writerMu.Unlock()

	t := &NomtStateTrie{
		handle:            n.handle,
		namespace:         n.namespace,
		wDirty:            newDirty,
		wOldValues:        newOldValues,
		wOldLoaded:        newOldLoaded,
		registry:          n.registry,
		isReplicationSync: n.isReplicationSync,
		registryChanged:   n.registryChanged,
		isHash:            n.isHash,
		changelogDB:       lockedChangelogDB,
	}
	t.readView.Store(&nomtReadView{
		dirty:        newDirty,
		committing:   newCommitting,
		commitTicket: view.commitTicket,
		rootHash:     view.rootHash,
	})
	return t
}

func (n *NomtStateTrie) CommitPayload() error {
	n.sessionMu.Lock()
	fs := n.pendingFinishedSession
	n.pendingFinishedSession = nil
	changes := n.pendingChangelog
	blockNum := n.pendingChangelogBlock
	n.pendingChangelog = nil
	n.pendingPreImages = nil
	n.pendingChangelogBlock = 0
	ticket := n.pendingCommitTicket
	n.pendingCommitTicket = nil
	n.sessionMu.Unlock()

	if fs == nil && len(changes) == 0 {
		view := n.loadReadView()
		if view != nil && view.commitTicket != nil && view.commitTicket.State() == NomtPersistenceFailed {
			return fmt.Errorf("cannot commit payload: session was aborted/failed")
		}
		if view != nil && len(view.committing) > 0 {
			if view.commitTicket != nil && view.commitTicket.State() != NomtPersistenceFailed {
				// Sibling trie in a shared batch commit whose session is held by the primary trie.
				// Invariant:
				// When multiple tries share a single NOMT session ticket (e.g. AccountStateDB and
				// SmartContractDB storage tries batched together), only the primary trie holds the
				// FinishedSession (*fs). Sibling tries have fs == nil, but retain their pending writes
				// in the `committing` read-view overlay.
				//
				// 1. While the shared ticket is NomtPersistencePending:
				//    We return nil without clearing the committing overlay. Concurrent readers of this
				//    sibling trie must continue reading through the `committing` overlay because the
				//    underlying NOMT mmap pages are not yet guaranteed to be durable on disk.
				//
				// 2. When the primary trie finishes fs.CommitPayload(h) and marks the ticket NomtPersistenceDurable:
				//    The underlying NOMT store now contains the committed state. Any subsequent call to
				//    CommitPayload() on this sibling trie (or subsequent read-view updates) safely clears
				//    the `committing` overlay via publishReadView(view.dirty, nil, ...).
				//
				// 3. If the primary trie fails (ticket is NomtPersistenceFailed), this branch is bypassed
				//    and the function returns an error below, ensuring fail-closed semantics.
				if view.commitTicket.State() == NomtPersistenceDurable {
					n.writerMu.Lock()
					n.publishReadView(view.dirty, nil, view.rootHash, view.commitTicket)
					n.writerMu.Unlock()
				}
				return nil
			}
			if ticket != nil {
				ticket.SetState(NomtPersistenceFailed)
			}
			return fmt.Errorf("cannot commit payload: committing overlay is present but finished session is nil (session aborted)")
		}
		if ticket != nil {
			ticket.SetState(NomtPersistenceDurable)
		}
		return nil
	}

	var commitErr error
	if n.changelogDB != nil && len(changes) > 0 {
		if err := n.changelogDB.WriteBlockChanges(blockNum, changes); err != nil {
			logger.Error("❌ [CommitPayload] Failed to write changelog (namespace=%s): %v", string(n.namespace), err)
			commitErr = err
		}
	}

	if fs != nil {
		n.handle.LockCommitPayload()
		if commitErr != nil {
			fs.Abort()
			n.handle.UnlockCommitPayload()
			if n.changelogDB != nil && blockNum > 0 {
				if err := n.changelogDB.RollbackAboveBlock(blockNum - 1); err != nil {
					logger.Warn("⚠️ [CommitPayload] Failed to rollback changelog after abort: %v", err)
				}
			}
		} else {
			err := fs.CommitPayload(n.handle)
			n.handle.UnlockCommitPayload()

			if err != nil {
				commitErr = err
				if n.changelogDB != nil && len(changes) > 0 && blockNum > 0 {
					if rbErr := n.changelogDB.RollbackAboveBlock(blockNum - 1); rbErr != nil {
						logger.Warn("⚠️ [CommitPayload] Failed to rollback changelog after fs.CommitPayload error: %v", rbErr)
					}
				}
			} else if string(n.namespace) == "account_state" && blockNum > 0 {
				storage.UpdateLastNomtCommittedBlock(blockNum)
			}
		}
	}

	if commitErr != nil {
		if ticket != nil {
			ticket.SetState(NomtPersistenceFailed)
		}
		n.setAsyncError(commitErr)
		return commitErr
	}

	if ticket != nil {
		ticket.SetState(NomtPersistenceDurable)
	}

	n.writerMu.Lock()
	view := n.loadReadView()
	n.publishReadView(view.dirty, nil, view.rootHash, ticket)
	n.writerMu.Unlock()

	return nil
}

type NomtPayload struct {
	trie            *NomtStateTrie
	finishedSession *nomt_ffi.FinishedSession
	doneOnce        sync.Once
	changes         []state_changelog.StateChange
	preImages       [][2][]byte
	blockNum        uint64
	commitTicket    *NomtPersistenceTicket
}

// PreImageBatch returns captured [rawKey, oldVal] undo pairs for validator nodes
// without a StateChangelogDB so backupDbWorker can persist compact undo records.
func (p *NomtPayload) PreImageBatch() [][2][]byte {
	if p == nil {
		return nil
	}
	return p.preImages
}

func (p *NomtPayload) SetBlockNumber(blockNum uint64) {
	if p != nil {
		p.blockNum = blockNum
	}
}

func (p *NomtPayload) Discard() {
	if p != nil {
		p.doneOnce.Do(func() {
			if p.finishedSession != nil {
				p.trie.handle.LockCommitPayload()
				p.finishedSession.Abort()
				p.trie.handle.UnlockCommitPayload()
				p.finishedSession = nil
			}
			p.changes = nil
			p.preImages = nil
			if p.commitTicket != nil {
				p.commitTicket.SetState(NomtPersistenceFailed)
			}
			p.trie.commitWg.Done()
		})
	}
}

func (n *NomtStateTrie) ExtractPendingPayload() *NomtPayload {
	n.sessionMu.Lock()
	fs := n.pendingFinishedSession
	n.pendingFinishedSession = nil
	changes := n.pendingChangelog
	preImages := n.pendingPreImages
	blockNum := n.pendingChangelogBlock
	n.pendingChangelog = nil
	n.pendingPreImages = nil
	n.pendingChangelogBlock = 0
	ticket := n.pendingCommitTicket
	n.pendingCommitTicket = nil
	n.sessionMu.Unlock()

	if fs == nil && len(changes) == 0 && len(preImages) == 0 {
		view := n.loadReadView()
		if view != nil && len(view.committing) > 0 {
			if ticket != nil {
				ticket.SetState(NomtPersistenceFailed)
			}
			return nil
		}
		if ticket != nil {
			ticket.SetState(NomtPersistenceDurable)
		}
		return nil
	}

	n.commitWg.Add(1)
	return &NomtPayload{
		trie:            n,
		finishedSession: fs,
		changes:         changes,
		preImages:       preImages,
		blockNum:        blockNum,
		commitTicket:    ticket,
	}
}

func (p *NomtPayload) WriteChangelog() error {
	if p == nil || p.trie == nil || p.trie.changelogDB == nil || len(p.changes) == 0 {
		return nil
	}
	if err := p.trie.changelogDB.WriteBlockChanges(p.blockNum, p.changes); err != nil {
		logger.Error("❌ [NomtPayload.WriteChangelog] Failed to write changelog (namespace=%s): %v", string(p.trie.namespace), err)
		return err
	}
	logger.Debug("📜 [NomtPayload.WriteChangelog] Successfully wrote %d changes for block %d (namespace=%s)", len(p.changes), p.blockNum, string(p.trie.namespace))
	p.changes = nil // Prevent duplicate writes in CommitAsync
	return nil
}

func (p *NomtPayload) CommitAsync() {
	if p == nil {
		return
	}
	p.doneOnce.Do(func() {
		go func() {
			defer p.trie.commitWg.Done()

			var commitErr error
			if p.finishedSession != nil {
				p.trie.handle.LockCommitPayload()
				err := commitFinishedSession(p.finishedSession, p.trie.handle)
				p.trie.handle.UnlockCommitPayload()
				p.finishedSession = nil

				if err != nil {
					commitErr = err
					p.trie.setAsyncError(err)
					logger.Error("❌ [NOMT-ASYNC-COMMIT] Failed to commit payload: %v", err)
				} else {
					logger.Debug("[NOMT-ASYNC-COMMIT] Successfully committed NOMT payload asynchronously")
					if string(p.trie.namespace) == "account_state" && p.blockNum > 0 {
						storage.UpdateLastNomtCommittedBlock(p.blockNum)
					}
				}
			}

			if commitErr == nil && p.trie.changelogDB != nil && len(p.changes) > 0 {
				if err := p.trie.changelogDB.WriteBlockChanges(p.blockNum, p.changes); err != nil {
					commitErr = err
					p.trie.setAsyncError(err)
					logger.Error("❌ [NOMT-ASYNC-COMMIT] Failed to write changelog (namespace=%s): %v", string(p.trie.namespace), err)
				}
				p.changes = nil
			}

			if commitErr != nil {
				if p.commitTicket != nil {
					p.commitTicket.SetState(NomtPersistenceFailed)
				}
				// CRITICAL FAIL-CLOSED FIX: Do NOT clear committing when persistence fails!
				// Fail-stop as well: the NOMT store is poisoned after the first failed commit, so every later block would be
				// executed against a store that no longer matches the network and this node would persist blocks with a
				// different hash (measured: ENOSPC on one validator, hash differs from block 4 on, see CLAIMS_LEDGER #15).
				// Halting lets the supervisor restart the node and re-sync it from peers instead of forking it.
				onAsyncPersistenceFailure(string(p.trie.namespace), p.blockNum, commitErr)
				return
			}

			if p.commitTicket != nil {
				p.commitTicket.SetState(NomtPersistenceDurable)
			}

			// Clear committing from readView since data is now on disk
			p.trie.writerMu.Lock()
			view := p.trie.loadReadView()
			p.trie.publishReadView(view.dirty, nil, view.rootHash, p.commitTicket)
			p.trie.writerMu.Unlock()
		}()
	})
}

func (p *NomtPayload) Wait() error {
	if p == nil || p.trie == nil {
		return nil
	}
	return p.trie.WaitCommitPayload()
}

// commitFinishedSession flushes a finished NOMT session to disk; tests replace it to inject a commit failure.
var commitFinishedSession = func(fs *nomt_ffi.FinishedSession, h *nomt_ffi.Handle) error { return fs.CommitPayload(h) }

// onAsyncPersistenceFailure is called when a background NOMT/changelog commit fails. It must not return in production;
// tests replace it.
var onAsyncPersistenceFailure = func(namespace string, blockNum uint64, err error) {
	fatal.Exit("NOMT async persistence failed (namespace=%s, block=%d): %v", namespace, blockNum, err)
}

func (n *NomtStateTrie) CommitPayloadAsync() {}

func (n *NomtStateTrie) setAsyncError(err error) {
	if err == nil {
		return
	}
	n.asyncErr.Store(&err)
}

func (n *NomtStateTrie) getAsyncError() error {
	pErr := n.asyncErr.Load()
	if pErr == nil {
		return nil
	}
	return *pErr
}

func (n *NomtStateTrie) WaitCommitPayload() error {
	// Block until all background CommitAsync goroutines finish.
	// This guarantees that all in-flight disk writes are fully flushed,
	// which is required before triggering an atomic database snapshot.
	n.commitWg.Wait()
	return n.getAsyncError()
}

// GetCommitBatch returns the entries from the last Commit for network replication.
// One-shot read: clears the stored batch after retrieval.
func (n *NomtStateTrie) GetCommitBatch() [][2][]byte {
	n.writerMu.Lock()
	defer n.writerMu.Unlock()
	batch := n.lastCommitBatch
	n.lastCommitBatch = nil
	return batch
}

// ApplyNomtReplicationBatches intercepts 'nomt:' prefixed keys from aggregated batches
// (received via AccountBatch from Master) and processes them for Sub-node state replication.
//
// PERFORMANCE FIX (Apr 2026): Sub nodes do NOT need to build a NOMT Merkle tree — they
// receive pre-computed state roots from Master. Writing 50K keys to NOMT with synchronous
// commit takes 4+ minutes, completely stalling sub-node sync. Instead, we simply strip the
// 'nomt:' prefix and keep the data in the PebbleDB batch for fast downstream writes.
// This reduces block apply time from minutes to milliseconds.
func ApplyNomtReplicationBatches(
	aggregatedBatches map[string][][2][]byte,
	changelogDB *state_changelog.StateChangelogDB,
	stakeChangelogDB *state_changelog.StateChangelogDB,
	blockNumber uint64,
) ([]NomtSessionToFlush, error) {
	sessions, _, err := ApplyNomtReplicationBatchesWithRollback(
		aggregatedBatches,
		changelogDB,
		stakeChangelogDB,
		nil,
		blockNumber,
	)
	return sessions, err
}

// ApplyNomtReplicationBatchesWithRollback applies NOMT replication batches while recording
// pre-image values for every touched NOMT keyPath so the caller can atomically roll back
// C++ NOMT handles, StateChangelogDBs, and lastNomtCommittedBlock if a subsequent step
// (such as KV BatchPut, Xapian FullDbLogs replay, or CommitBlockState) fails.
func ApplyNomtReplicationBatchesWithRollback(
	aggregatedBatches map[string][][2][]byte,
	changelogDB *state_changelog.StateChangelogDB,
	stakeChangelogDB *state_changelog.StateChangelogDB,
	scChangelogDB *state_changelog.StateChangelogDB,
	blockNumber uint64,
) ([]NomtSessionToFlush, func() error, error) {
	sessions, _, rollbackNomt, err := ApplyNomtReplicationBatchesWithPreImages(
		aggregatedBatches,
		changelogDB,
		stakeChangelogDB,
		scChangelogDB,
		blockNumber,
	)
	return sessions, rollbackNomt, err
}

// ApplyNomtReplicationBatchesWithPreImages behaves like ApplyNomtReplicationBatchesWithRollback
// and additionally returns pre-image undo pairs ([rawKey, oldVal]) for validator namespaces that
// do not have a StateChangelogDB enabled (account_state, stake_db).
func ApplyNomtReplicationBatchesWithPreImages(
	aggregatedBatches map[string][][2][]byte,
	changelogDB *state_changelog.StateChangelogDB,
	stakeChangelogDB *state_changelog.StateChangelogDB,
	scChangelogDB *state_changelog.StateChangelogDB,
	blockNumber uint64,
) ([]NomtSessionToFlush, map[string][][2][]byte, func() error, error) {
	var sessionsToFlush []NomtSessionToFlush
	noopRollback := func() error { return nil }
	preImagesByNamespace := make(map[string][][2][]byte)

	if globalStateBackend != BackendNOMT {
		return sessionsToFlush, preImagesByNamespace, noopRollback, nil
	}

	prevNomtCommittedBlock := storage.GetLastNomtCommittedBlock()

	type nomtUndoStep struct {
		handleNamespace string
		keyPrefix       string
		isStakeDB       bool
		forwardTrie     *NomtStateTrie
		keys            [][]byte
		oldValues       [][]byte
	}
	var undoSteps []nomtUndoStep

	capturePreImages := func(t *NomtStateTrie, keys [][]byte) ([][]byte, [][]byte) {
		seen := make(map[string]struct{}, len(keys))
		var uKeys, uVals [][]byte
		for _, k := range keys {
			ks := string(k)
			if _, exists := seen[ks]; exists {
				continue
			}
			seen[ks] = struct{}{}
			kCopy := append([]byte(nil), k...)
			oldVal, err := t.Get(k)
			var vCopy []byte
			if err == nil && len(oldVal) > 0 {
				vCopy = append([]byte(nil), oldVal...)
			}
			uKeys = append(uKeys, kCopy)
			uVals = append(uVals, vCopy)
		}
		return uKeys, uVals
	}

	rollbackNomt := func() error {
		var firstErr error
		for i := len(undoSteps) - 1; i >= 0; i-- {
			step := undoSteps[i]
			if step.forwardTrie != nil {
				_ = step.forwardTrie.WaitCommitPayload()
			}
			if len(step.keys) == 0 || step.handleNamespace == "" {
				continue
			}
			h, hErr := GetOrInitNomtHandle(step.handleNamespace)
			if hErr != nil || h == nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("rollback NOMT GetOrInitNomtHandle (%s): %w", step.handleNamespace, hErr)
				}
				continue
			}
			ut := NewNomtStateTrie(h, false, step.keyPrefix)
			if !step.isStakeDB {
				ut.SetReplicationSync(true)
			}
			if err := ut.BatchUpdate(step.keys, step.oldValues); err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("rollback NOMT BatchUpdate (%s): %w", step.keyPrefix, err)
				}
				continue
			}
			if _, _, _, err := ut.Commit(true); err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("rollback NOMT Commit (%s): %w", step.keyPrefix, err)
				}
				continue
			}
			if err := ut.CommitPayload(); err != nil && firstErr == nil {
				firstErr = fmt.Errorf("rollback NOMT CommitPayload (%s): %w", step.keyPrefix, err)
			}
			_ = ut.WaitCommitPayload()

			// Clean up file-backed registry entries for keys newly inserted by the failed block
			skipReg := strings.HasPrefix(step.keyPrefix, "smart_contract_storage") || step.keyPrefix == "transaction_state" || step.keyPrefix == "receipts"
			if !skipReg && ut.registry != nil {
				removedAny := false
				ut.registry.mu.Lock()
				for j, k := range step.keys {
					if len(step.oldValues[j]) == 0 {
						hk := hex.EncodeToString(k)
						if _, existed := ut.registry.keys[hk]; existed {
							delete(ut.registry.keys, hk)
							removedAny = true
						}
					}
				}
				emptyAfterRemove := len(ut.registry.keys) == 0
				ut.registry.pendingNew = nil
				ut.registry.mu.Unlock()

				if removedAny {
					if emptyAfterRemove {
						ut.registry.persistMu.Lock()
						_ = os.Remove(registryFilePath(h.GetPath(), step.keyPrefix))
						ut.registry.persistMu.Unlock()
					} else {
						ut.persistRegistryFullRewrite()
						_ = ut.WaitCommitPayload()
					}
				}
			}
		}

		targetBlock := uint64(0)
		if blockNumber > 0 {
			targetBlock = blockNumber - 1
		}
		for _, cl := range []*state_changelog.StateChangelogDB{changelogDB, stakeChangelogDB, scChangelogDB} {
			if cl != nil {
				if err := cl.RollbackAboveBlock(targetBlock); err != nil && firstErr == nil {
					firstErr = fmt.Errorf("rollback StateChangelogDB above %d: %w", targetBlock, err)
				}
			}
		}
		storage.ForceSetLastNomtCommittedBlock(prevNomtCommittedBlock)
		return firstErr
	}

	// Deterministic order across namespaces
	namespaceOrder := []struct {
		batchName string
		namespace string
	}{
		{"Account", "account_state"},
		{"SC Storage", "smart_contract_storage"},
		{"StakeState", "stake_db"},
		{"Receipt", "receipts"},
		{"Transaction", "transaction_state"},
	}

	for _, nsEntry := range namespaceOrder {
		batchName := nsEntry.batchName
		namespace := nsEntry.namespace
		batch, ok := aggregatedBatches[batchName]
		if !ok || len(batch) == 0 {
			continue
		}

		var nomtKeys, nomtValues [][]byte
		var nonNomtBatch [][2][]byte

		for _, kv := range batch {
			if batchName == "SC Storage" {
				if len(kv[0]) >= 25 && string(kv[0][20:25]) == "nomt:" {
					newKey := make([]byte, 0, len(kv[0])-5)
					newKey = append(newKey, kv[0][:20]...)
					newKey = append(newKey, kv[0][25:]...)
					nomtKeys = append(nomtKeys, newKey)
					nomtValues = append(nomtValues, kv[1])
				} else {
					nonNomtBatch = append(nonNomtBatch, kv)
				}
			} else {
				if len(kv[0]) >= 5 && string(kv[0][:5]) == "nomt:" {
					nomtKeys = append(nomtKeys, kv[0][5:])
					nomtValues = append(nomtValues, kv[1])
				} else {
					nonNomtBatch = append(nonNomtBatch, kv)
				}
			}
		}

		if len(nomtKeys) > 0 {
			handle, err := GetOrInitNomtHandle(namespace)
			if err != nil {
				_ = rollbackNomt()
				return sessionsToFlush, nil, noopRollback, fmt.Errorf("failed to init NOMT handle for sync: %w", err)
			}

			if batchName == "SC Storage" {
				type perContractData struct {
					keys   [][]byte
					values [][]byte
				}
				groupedByAddr := make(map[string]*perContractData)

				for i, key := range nomtKeys {
					if len(key) < 20 {
						logger.Warn("🔧 [NOMT-SYNC] SC Storage key too short (%d bytes), skipping", len(key))
						continue
					}
					addrHex := hex.EncodeToString(key[:20])
					slotKey := key[20:]
					group, ok := groupedByAddr[addrHex]
					if !ok {
						group = &perContractData{}
						groupedByAddr[addrHex] = group
					}
					group.keys = append(group.keys, slotKey)
					group.values = append(group.values, nomtValues[i])
				}

				var sortedAddrs []string
				for addrHex := range groupedByAddr {
					sortedAddrs = append(sortedAddrs, addrHex)
				}
				slices.Sort(sortedAddrs)

				if scChangelogDB != nil && blockNumber > 0 && scChangelogDB.GetHighestBlock() == 0 && scChangelogDB.GetStartBlock() == 0 {
					if _, _, found, _ := scChangelogDB.GetRootAtOrBefore(blockNumber - 1); !found {
						if preRoot, rErr := handle.Root(); rErr == nil {
							if preRoot == ([32]byte{}) {
								_ = scChangelogDB.SetBlockRoot(0, preRoot[:])
							} else {
								_ = scChangelogDB.SetBlockRoot(blockNumber-1, preRoot[:])
							}
						}
					}
				}

				var scChanges []state_changelog.StateChange
				totalKeys := 0
				for _, addrHex := range sortedAddrs {
					group := groupedByAddr[addrHex]
					keyPrefix := namespace + "_" + addrHex
					t := NewNomtStateTrie(handle, false, keyPrefix)
					t.SetReplicationSync(true)
					uKeys, uVals := capturePreImages(t, group.keys)
					if scChangelogDB != nil && blockNumber > 0 {
						addrBytes, decErr := hex.DecodeString(addrHex)
						if decErr == nil && len(addrBytes) == 20 {
							latestValBySlot := make(map[string][]byte, len(group.keys))
							for idx, sk := range group.keys {
								latestValBySlot[string(sk)] = group.values[idx]
							}
							for idx, sk := range uKeys {
								changeKey := make([]byte, 20+len(sk))
								copy(changeKey, addrBytes)
								copy(changeKey[20:], sk)
								scChanges = append(scChanges, state_changelog.StateChange{
									Key:      changeKey,
									OldValue: uVals[idx],
									NewValue: latestValBySlot[string(sk)],
								})
							}
						}
					}
					if err := t.BatchUpdate(group.keys, group.values); err != nil {
						_ = rollbackNomt()
						return sessionsToFlush, nil, noopRollback, fmt.Errorf("failed to apply nomt sync batch for contract %s: %w", addrHex, err)
					}
					if _, _, _, err := t.Commit(true); err != nil {
						_ = rollbackNomt()
						return sessionsToFlush, nil, noopRollback, fmt.Errorf("failed to commit nomt sync batch for contract %s: %w", addrHex, err)
					}
					undoSteps = append(undoSteps, nomtUndoStep{
						handleNamespace: namespace,
						keyPrefix:       keyPrefix,
						isStakeDB:       false,
						forwardTrie:     t,
						keys:            uKeys,
						oldValues:       uVals,
					})
					if err := t.CommitPayload(); err != nil {
						_ = rollbackNomt()
						return sessionsToFlush, nil, noopRollback, fmt.Errorf("failed to flush nomt sync batch for contract %s: %w", addrHex, err)
					}
					totalKeys += len(group.keys)
				}
				if scChangelogDB != nil && blockNumber > 0 && len(scChanges) > 0 {
					if err := scChangelogDB.WriteBlockChanges(blockNumber, scChanges); err != nil {
						_ = rollbackNomt()
						return sessionsToFlush, nil, noopRollback, fmt.Errorf("failed to write SC changelog for block %d: %w", blockNumber, err)
					}
					postRoot, rErr := handle.Root()
					if rErr != nil {
						_ = rollbackNomt()
						return sessionsToFlush, nil, noopRollback, fmt.Errorf("failed to read SC NOMT root after block %d: %w", blockNumber, rErr)
					}
					if err := scChangelogDB.SetBlockRoot(blockNumber, postRoot[:]); err != nil {
						_ = rollbackNomt()
						return sessionsToFlush, nil, noopRollback, fmt.Errorf("failed to record SC NOMT root for block %d: %w", blockNumber, err)
					}
				}
				logger.Info("🔧 [NOMT-SYNC] Node rebuilt %d keys across %d contracts to NOMT for %s",
					totalKeys, len(groupedByAddr), namespace)
			} else {
				preRoot, _ := handle.Root()
				logger.Info("[FORK-DIAG][NOMT-SYNC-PRE] namespace=%s, keys=%d, handleRoot=%x",
					namespace, len(nomtKeys), preRoot[:8])

				trie := NewNomtStateTrie(handle, false, namespace)

				if namespace == "account_state" {
					trie.SetChangelogDB(changelogDB)
				} else if namespace == "stake_db" {
					trie.SetChangelogDB(stakeChangelogDB)
				}

				if blockNumber > 0 {
					trie.SetCurrentCommitBlock(blockNumber)
				}

				if namespace != "stake_db" {
					trie.SetReplicationSync(true)
				}

				uKeys, uVals := capturePreImages(trie, nomtKeys)
				if err := trie.BatchUpdate(nomtKeys, nomtValues); err != nil {
					_ = rollbackNomt()
					return sessionsToFlush, nil, noopRollback, fmt.Errorf("failed to apply nomt sync batch: %w", err)
				}
				if _, _, _, err := trie.Commit(true); err != nil {
					_ = rollbackNomt()
					return sessionsToFlush, nil, noopRollback, fmt.Errorf("failed to commit nomt sync batch: %w", err)
				}
				undoSteps = append(undoSteps, nomtUndoStep{
					handleNamespace: namespace,
					keyPrefix:       namespace,
					isStakeDB:       namespace == "stake_db",
					forwardTrie:     trie,
					keys:            uKeys,
					oldValues:       uVals,
				})
				if (namespace == "account_state" && changelogDB == nil) || (namespace == "stake_db" && stakeChangelogDB == nil) {
					pairs := make([][2][]byte, len(uKeys))
					for j := range uKeys {
						pairs[j] = [2][]byte{uKeys[j], uVals[j]}
					}
					preImagesByNamespace[namespace] = pairs
				}
				if err := trie.CommitPayload(); err != nil {
					_ = rollbackNomt()
					return sessionsToFlush, nil, noopRollback, fmt.Errorf("failed to flush nomt sync batch: %w", err)
				}

				postRoot, _ := handle.Root()
				logger.Info("[FORK-DIAG][NOMT-SYNC-POST] namespace=%s, keys=%d, handleRoot=%x",
					namespace, len(nomtKeys), postRoot[:8])
				logger.Info("🔧 [NOMT-SYNC] Node rebuilt %d keys to NOMT trie for %s", len(nomtKeys), namespace)
			}
		}

		if len(nonNomtBatch) > 0 {
			aggregatedBatches[batchName] = nonNomtBatch
		} else {
			delete(aggregatedBatches, batchName)
		}
	}

	for batchName, batch := range aggregatedBatches {
		if batchName == "Account" || batchName == "SC Storage" || batchName == "StakeState" {
			continue
		}
		var nonNomtBatch [][2][]byte
		for _, kv := range batch {
			if len(kv[0]) >= 5 && string(kv[0][:5]) == "nomt:" {
				continue
			}
			nonNomtBatch = append(nonNomtBatch, kv)
		}
		if len(nonNomtBatch) > 0 {
			aggregatedBatches[batchName] = nonNomtBatch
		} else {
			delete(aggregatedBatches, batchName)
		}
	}

	return sessionsToFlush, preImagesByNamespace, rollbackNomt, nil
}

// GenerateProof generates a Merkle proof for a specific key
func (n *NomtStateTrie) GenerateProof(key []byte) ([]byte, error) {
	// Hash the raw key to get the 32-byte KeyPath
	keyPath := addressToKeyPathWithNamespace(n.namespace, key)

	// Call the C-FFI bridge
	proof, err := n.handle.GenerateProof(keyPath)
	if err != nil {
		return nil, fmt.Errorf("NomtStateTrie GenerateProof failed: %w", err)
	}

	return proof, nil
}

// NomtDirtyState represents the uncommitted dirty state of a NomtStateTrie.
type NomtDirtyState struct {
	Dirty     map[string]*nomtDirtyEntry
	OldValues map[string][]byte
	OldLoaded map[string]bool
	Prefix    []byte
}

// ExportDirty safely extracts the current dirty state without committing it.
func (n *NomtStateTrie) ExportDirty() NomtDirtyState {
	n.writerMu.Lock()
	defer n.writerMu.Unlock()
	return NomtDirtyState{
		Dirty:     n.wDirty,
		OldValues: n.wOldValues,
		OldLoaded: n.wOldLoaded,
	}
}

// ClearDirty clears the writer buffers and publishes a new read view.
func (n *NomtStateTrie) ClearDirty(newRoot e_common.Hash, ticket ...*NomtPersistenceTicket) {
	n.writerMu.Lock()
	defer n.writerMu.Unlock()

	committingSnapshot := n.wDirty
	n.wDirty = make(map[string]*nomtDirtyEntry)
	n.wOldValues = make(map[string][]byte)
	n.wOldLoaded = make(map[string]bool)

	// Commit() records the replication batch here; the batched path (CommitBatchRaw) bypasses Commit(), so it
	// must be recorded too. SyncOnly nodes receive contract storage ONLY through this batch
	// (SmartContractDB.CommitAllStorage reads it via GetCommitBatch); without it they silently miss every
	// contract-storage write.
	n.lastCommitBatch = nomtReplicationBatch(committingSnapshot)

	var t *NomtPersistenceTicket
	if len(ticket) > 0 && ticket[0] != nil {
		t = ticket[0]
	} else if len(committingSnapshot) > 0 {
		t = NewNomtPersistenceTicket()
		n.sessionMu.Lock()
		if n.pendingCommitTicket == nil {
			n.pendingCommitTicket = t
		}
		n.sessionMu.Unlock()
	}

	n.publishReadView(
		make(map[string]*nomtDirtyEntry),
		committingSnapshot, // keep in readView until asynchronously committed
		newRoot,
		t,
	)
}

// nomtReplicationBatch builds the "nomt:"-prefixed (original key, value) batch, in key order, that SyncOnly
// nodes consume; it is the same batch Commit() builds.
func nomtReplicationBatch(dirty map[string]*nomtDirtyEntry) [][2][]byte {
	sortedKeys := make([]string, 0, len(dirty))
	for hexKey := range dirty {
		sortedKeys = append(sortedKeys, hexKey)
	}
	sort.Strings(sortedKeys)
	batch := make([][2][]byte, 0, len(dirty))
	for _, hexKey := range sortedKeys {
		entry := dirty[hexKey]
		nomtKey := make([]byte, 5+len(entry.originalKey))
		copy(nomtKey[:5], "nomt:")
		copy(nomtKey[5:], entry.originalKey)
		batch = append(batch, [2][]byte{nomtKey, entry.value})
	}
	return batch
}

// CommitBatchRaw groups multiple dirty states into a single NOMT session to ensure
// atomicity across multiple trie instances sharing the same handle (e.g. SmartContractDB).
func CommitBatchRaw(handle *nomt_ffi.Handle, dirtyStates []NomtDirtyState, changelogDB *state_changelog.StateChangelogDB, blockNumber uint64) (e_common.Hash, *nomt_ffi.FinishedSession, []state_changelog.StateChange, error) {
	if handle == nil {
		return e_common.Hash{}, nil, nil, fmt.Errorf("CommitBatchRaw: nil handle")
	}

	totalDirty := 0
	for _, s := range dirtyStates {
		totalDirty += len(s.Dirty)
	}
	if totalDirty == 0 {
		return e_common.Hash{}, nil, nil, nil
	}

	writes := make([][32]byte, 0, totalDirty)
	writeVals := make([][]byte, 0, totalDirty)
	reads := make([][32]byte, 0, totalDirty)
	readVals := make([][]byte, 0, totalDirty)

	var changes []state_changelog.StateChange

	for _, state := range dirtyStates {
		if len(state.Dirty) == 0 {
			continue
		}
		sortedDirtyKeys := make([]string, 0, len(state.Dirty))
		for hexKey := range state.Dirty {
			sortedDirtyKeys = append(sortedDirtyKeys, hexKey)
		}
		sort.Strings(sortedDirtyKeys)

		for _, hexKey := range sortedDirtyKeys {
			entry := state.Dirty[hexKey]
			writes = append(writes, entry.keyPath)
			writeVals = append(writeVals, entry.value)

			if oldVal, ok := state.OldValues[hexKey]; ok {
				reads = append(reads, entry.keyPath)
				readVals = append(readVals, oldVal)
			}
			var changeKey []byte
			if len(state.Prefix) > 0 {
				changeKey = make([]byte, len(state.Prefix)+len(entry.originalKey))
				copy(changeKey, state.Prefix)
				copy(changeKey[len(state.Prefix):], entry.originalKey)
			} else {
				changeKey = entry.originalKey
			}

			changes = append(changes, state_changelog.StateChange{
				Key:      changeKey,
				OldValue: state.OldValues[hexKey],
				NewValue: entry.value,
			})
		}
	}

	// Synchronous changelog write to guarantee crash safety BEFORE modifying mmap
	if changelogDB != nil && len(changes) > 0 {
		if blockNumber > 0 && changelogDB.GetHighestBlock() == 0 && changelogDB.GetStartBlock() == 0 {
			if _, _, found, _ := changelogDB.GetRootAtOrBefore(blockNumber - 1); !found {
				if preRoot, rErr := handle.Root(); rErr == nil {
					if preRoot == ([32]byte{}) {
						_ = changelogDB.SetBlockRoot(0, preRoot[:])
					} else {
						_ = changelogDB.SetBlockRoot(blockNumber-1, preRoot[:])
					}
				}
			}
		}
		if err := changelogDB.WriteBlockChanges(blockNumber, changes); err != nil {
			return e_common.Hash{}, nil, nil, fmt.Errorf("failed to sync changelog: %v", err)
		}
	}

	session := nomt_ffi.BeginSession(handle)
	if session == nil {
		return e_common.Hash{}, nil, nil, fmt.Errorf("CommitBatchRaw: BeginSession failed")
	}

	if len(reads) > 0 {
		if err := session.BatchRecordRead(reads, readVals); err != nil {
			session.Abort()
			return e_common.Hash{}, nil, nil, fmt.Errorf("CommitBatchRaw: BatchRecordRead failed: %w", err)
		}
	}

	if len(writes) > 0 {
		if err := session.BatchWrite(writes, writeVals); err != nil {
			session.Abort()
			return e_common.Hash{}, nil, nil, fmt.Errorf("CommitBatchRaw: BatchWrite failed: %w", err)
		}
	}

	newRootArray, fs, err := session.Finish(handle)
	if err != nil {
		return e_common.Hash{}, nil, nil, fmt.Errorf("CommitBatchRaw: Finish failed: %w", err)
	}
	newRoot := e_common.BytesToHash(newRootArray[:])

	// Record the root this block produced so crash recovery can verify a rollback to it. If it cannot be
	// recorded the block must not proceed: release the finished session and fail closed.
	if changelogDB != nil && len(changes) > 0 {
		if err := changelogDB.SetBlockRoot(blockNumber, newRoot[:]); err != nil {
			fs.Abort()
			return e_common.Hash{}, nil, nil, fmt.Errorf("CommitBatchRaw: failed to record block root: %w", err)
		}
	}

	return newRoot, fs, changes, nil
}

// GetHandle returns the underlying NOMT handle.
func (n *NomtStateTrie) GetHandle() *nomt_ffi.Handle {
	return n.handle
}

func (n *NomtStateTrie) GetPendingSession() *nomt_ffi.FinishedSession {
	return n.pendingFinishedSession
}

// SetPendingSession assigns a FinishedSession to this trie to be flushed later.
func (n *NomtStateTrie) SetPendingSession(fs *nomt_ffi.FinishedSession) {
	n.sessionMu.Lock()
	defer n.sessionMu.Unlock()
	n.pendingFinishedSession = fs
}

// SetPendingChangelog sets the pending changelog for the trie.
func (n *NomtStateTrie) SetPendingChangelog(changes []state_changelog.StateChange, blockNum uint64) {
	n.sessionMu.Lock()
	defer n.sessionMu.Unlock()
	n.pendingChangelog = changes
	n.pendingChangelogBlock = blockNum
}

// SetPendingCommitTicket sets the pending persistence ticket for the trie.
func (n *NomtStateTrie) SetPendingCommitTicket(ticket *NomtPersistenceTicket) {
	n.sessionMu.Lock()
	defer n.sessionMu.Unlock()
	n.pendingCommitTicket = ticket
}

// GetNomtKeyValues reads the current persisted values for the given raw keys directly from the
// NOMT namespace handle. Missing keys yield nil entries in the returned slice.
func GetNomtKeyValues(namespace string, keys [][]byte) ([][]byte, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	handle, err := GetOrInitNomtHandle(namespace)
	if err != nil {
		return nil, fmt.Errorf("GetNomtKeyValues: GetOrInitNomtHandle(%s): %w", namespace, err)
	}
	nsBytes := []byte(namespace)
	out := make([][]byte, len(keys))
	for i, k := range keys {
		keyPath := addressToKeyPathWithNamespace(nsBytes, k)
		val, found, readErr := handle.StateDbGet(keyPath)
		if readErr != nil {
			return nil, fmt.Errorf("GetNomtKeyValues: StateDbGet(%s): %w", namespace, readErr)
		}
		if found && len(val) > 0 {
			out[i] = append([]byte(nil), val...)
		}
	}
	return out, nil
}

// RollbackNomtNamespaceKeys updates or deletes specific raw keys in a NOMT namespace handle
// without wiping unrelated pre-existing keys (used e.g. by validator fork rollback via BackupDb).
func RollbackNomtNamespaceKeys(namespace string, keys [][]byte, values [][]byte) error {
	if len(keys) == 0 {
		return nil
	}
	if len(keys) != len(values) {
		return fmt.Errorf("RollbackNomtNamespaceKeys: mismatched keys (%d) and values (%d) lengths", len(keys), len(values))
	}
	handle, err := GetOrInitNomtHandle(namespace)
	if err != nil {
		return fmt.Errorf("RollbackNomtNamespaceKeys: GetOrInitNomtHandle(%s): %w", namespace, err)
	}
	t := NewNomtStateTrie(handle, false, namespace)
	if err := t.BatchUpdate(keys, values); err != nil {
		return fmt.Errorf("RollbackNomtNamespaceKeys: BatchUpdate(%s): %w", namespace, err)
	}
	if _, _, _, err := t.Commit(true); err != nil {
		return fmt.Errorf("RollbackNomtNamespaceKeys: Commit(%s): %w", namespace, err)
	}
	if err := t.CommitPayload(); err != nil {
		return fmt.Errorf("RollbackNomtNamespaceKeys: CommitPayload(%s): %w", namespace, err)
	}
	// Drain async incremental registry append goroutine launched by Commit(true) before
	// rewriting the full registry file so deleted fork keys cannot be re-appended on disk.
	t.commitWg.Wait()
	t.registry.mu.Lock()
	for i, k := range keys {
		hexKey := hex.EncodeToString(k)
		if len(values[i]) == 0 {
			delete(t.registry.keys, hexKey)
		} else {
			keyCopy := make([]byte, len(k))
			copy(keyCopy, k)
			t.registry.keys[hexKey] = keyCopy
		}
	}
	t.registry.pendingNew = nil
	t.registry.mu.Unlock()
	t.persistRegistryFullRewrite()
	t.commitWg.Wait()
	return nil
}
