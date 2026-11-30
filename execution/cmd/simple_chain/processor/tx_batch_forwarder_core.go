// @title processor/block_processor_txs.go
// @markdown processor/block_processor_txs.go - Transaction processing for unified block proposer node
package processor

import (
	"fmt"
	"time"

	"github.com/meta-node-blockchain/meta-node/pkg/blockchain"
	"github.com/meta-node-blockchain/meta-node/pkg/blockchain/tx_processor"
	mt_config "github.com/meta-node-blockchain/meta-node/pkg/config"
	"github.com/meta-node-blockchain/meta-node/pkg/logger"

	"github.com/meta-node-blockchain/meta-node/executor"
	"github.com/meta-node-blockchain/meta-node/pkg/rollup/raftfeed"
	"github.com/meta-node-blockchain/meta-node/pkg/transaction"
	"github.com/meta-node-blockchain/meta-node/types"
	"github.com/meta-node-blockchain/meta-node/types/network"
)

// batchSubmitter picks where a marshalled batch goes: the raft feed in raft mode, the Rust FFI otherwise. A false
// result means "not accepted, keep the batch and retry" in both cases, so the raft feed must return true only
// once it really accepted the batch (see raftfeed.Submit).
func batchSubmitter() func([]byte) bool {
	if raftfeed.Enabled() {
		return raftfeed.Submit
	}
	return executor.SubmitTransactionBatch
}

// TxBatchForwarder handles transaction processing and forwarding to Rust FFI
type TxBatchForwarder struct {
	transactionProcessor *TransactionProcessor
	config               *mt_config.SimpleChainConfig
	chainState           *blockchain.ChainState
	connectionsManager   network.ConnectionsManager
	messageSender        network.MessageSender
}

func NewTxBatchForwarder(
	transactionProcessor *TransactionProcessor,
	config *mt_config.SimpleChainConfig,
	chainState *blockchain.ChainState,
	connectionsManager network.ConnectionsManager,
	messageSender network.MessageSender,
) *TxBatchForwarder {
	return &TxBatchForwarder{
		transactionProcessor: transactionProcessor,
		config:               config,
		chainState:           chainState,
		connectionsManager:   connectionsManager,
		messageSender:        messageSender,
	}
}

func (bf *TxBatchForwarder) StartForwardingLoop() {
	fmt.Printf("🚀 [TX FLOW] Starting TxsProcessor2 goroutine\n")
	ticker := time.NewTicker(1 * time.Millisecond) // 1ms poll for faster TX processing
	defer ticker.Stop()

	// Max transactions per forwarded batch. 4000 measured +12.05% end-to-end TPS over 2000 on the Raft path
	// (note/evidence/batchcap_tps_ab_20261023/REPORT.md); the BFT/Rust path was not measured. The Rust transaction
	// consumer splits a batch that exceeds its block limits and carries the rest into the next block, so a larger batch
	// is never dropped.
	const maxTransactionsPerBatch = 4000

	// Block size capping: Limit total transactions processed per block tick.
	// Return any excess transactions back to the pool to be processed in the
	// next blocks.
	const targetBlockSize = 8000

	// maxPoolDrainPerTick bounds how many raw transactions
	// ProcessTransactionsInPoolSub pulls from the pool this tick, before
	// nonce-order filtering. Added 2026-09-02: without a cap, a large backlog
	// (built up whenever the offered load exceeds targetBlockSize per tick --
	// now common since a client-side retry fix elsewhere makes the RPC layer
	// accept nearly all offered load instead of hard-rejecting the excess)
	// meant every tick re-sorted and re-nonce-validated the ENTIRE backlog
	// just to use targetBlockSize of it, and re-queued the rest -- an
	// O(backlog) cost paid on every tick regardless of backlog size. Measured
	// at a 3.7-million-tx backlog: 16-24 SECONDS per tick just for that sort,
	// while only netting ~8,000 fewer pending afterwards -- draining fully
	// projected at ~2.5 hours. 5x targetBlockSize gives real headroom for
	// nonce-order filtering losses (some drained txs will be "future" and
	// get re-queued rather than used) while keeping each tick's cost bounded
	// by a constant instead of by the backlog. The pre-existing round-robin
	// drainCursor (see TransactionsWithAggSign) still guarantees every
	// shard's transactions get their turn -- capping just spreads that
	// guarantee's cost across the ticks it takes to complete one rotation,
	// instead of paying for a full rotation on every single tick.
	const maxPoolDrainPerTick = targetBlockSize * 5

	// TBAB: Throughput-Based Adaptive Batching state
	emaTPS := 0.0
	lastBatchTime := time.Now()
	cycleCount := uint64(0)
	var lastRaceWarn time.Time
	var raceWarnSuppressed uint64

	for {
		<-ticker.C

		setEmptyBlock := false
		poolSizeBefore := bf.transactionProcessor.transactionPool.CountTransactions()

		// Kiểm tra pool size trước khi lấy transactions
		if poolSizeBefore == 0 {
			continue
		}

		cycleCount++
		if cycleCount%1000 == 0 {
			logger.Debug("[TX FLOW] TxsProcessor2: poolSizeBefore=%d, emaTPS=%.2f", poolSizeBefore, emaTPS)
		}

		// BATCH ACCUMULATION: Throughput-Based Adaptive Batching (TBAB)
		// Dynamically adjust timeout based on real-time TPS
		var batchAccumulationTimeout time.Duration
		var minBatchSize int
		if emaTPS < 1000 {
			batchAccumulationTimeout = 2 * time.Millisecond // Low latency for low load
			minBatchSize = 500
		} else if emaTPS < 10000 {
			batchAccumulationTimeout = 5 * time.Millisecond // Balanced
			minBatchSize = 1500
		} else {
			batchAccumulationTimeout = 10 * time.Millisecond // Max throughput for extreme load (push faster to keep pipeline hot)
			minBatchSize = 3000
		}

		const batchAccumulationCheckInterval = 1 * time.Millisecond

		accumulationStart := time.Now()
		lastPoolSize := poolSizeBefore
		stagnantCycles := 0
		for {
			elapsed := time.Since(accumulationStart)
			if elapsed >= batchAccumulationTimeout {
				break // Timeout — drain whatever we have
			}

			currentPoolSize := bf.transactionProcessor.transactionPool.CountTransactions()

			if currentPoolSize >= minBatchSize {
				break
			}

			if currentPoolSize == lastPoolSize {
				stagnantCycles++
				// ADAPTIVE BATCHING: If no new TXs arrive for 10ms, flush immediately
				if stagnantCycles >= 10 {
					break
				}
			} else {
				stagnantCycles = 0
			}

			lastPoolSize = currentPoolSize
			time.Sleep(batchAccumulationCheckInterval)
		}

		poolSizeBefore = bf.transactionProcessor.transactionPool.CountTransactions()
		txs, drainID := bf.transactionProcessor.ProcessTransactionsInPoolSub(setEmptyBlock, maxPoolDrainPerTick)
		poolSizeAfter := bf.transactionProcessor.transactionPool.CountTransactions()

		// TBAB: Update TPS
		totalTxs := len(txs)
		now := time.Now()
		elapsedSecs := now.Sub(lastBatchTime).Seconds()
		if elapsedSecs > 0 {
			currentTPS := float64(totalTxs) / elapsedSecs
			emaTPS = (emaTPS * 0.8) + (currentTPS * 0.2) // EMA smoothing
		}
		lastBatchTime = now

		if len(txs) == 0 {
			if poolSizeBefore > 0 {
				if lastRaceWarn.IsZero() || now.Sub(lastRaceWarn) >= 30*time.Second {
					logger.Warn("⚠️  [TX FLOW] TxsProcessor2: Race condition detected! pool_size=%d->%d, retrieved 0 txs (suppressed=%d in last 30s). Sleeping 10ms.",
						poolSizeBefore, poolSizeAfter, raceWarnSuppressed)
					lastRaceWarn = now
					raceWarnSuppressed = 0
				} else {
					raceWarnSuppressed++
				}
				// Backoff to prevent 100% CPU spin loop when pool contains only future nonces
				time.Sleep(10 * time.Millisecond)
			} else if raceWarnSuppressed > 0 {
				raceWarnSuppressed = 0
			}
			continue
		}
		raceWarnSuppressed = 0

		if len(txs) > targetBlockSize {
			remainingTxs := txs[targetBlockSize:]
			requeued := 0
			if bf.transactionProcessor != nil && bf.transactionProcessor.TxValidatorPool != nil {
				requeued = bf.transactionProcessor.TxValidatorPool.RequeueTransactionsWithDrainID(remainingTxs, drainID)
			} else if bf.transactionProcessor != nil && bf.transactionProcessor.transactionPool != nil {
				requeued = bf.transactionProcessor.transactionPool.RequeueTransactionsWithDrainID(remainingTxs, drainID)
			}
			if requeued < len(remainingTxs) {
				logger.Warn("⚠️ [TX FLOW] Requeue count mismatch: expected %d, requeued %d (drainID=%d)", len(remainingTxs), requeued, drainID)
			}
			txs = txs[:targetBlockSize]
			totalTxs = len(txs) // Update totalTxs to match the capped list
		}

		// Chia nhỏ batch nếu có quá nhiều transaction để tránh quá tải
		if totalTxs > maxTransactionsPerBatch {
			logger.Debug("📦 [TX FLOW] TxsProcessor2: Retrieved %d transactions, splitting into batches of %d",
				totalTxs, maxTransactionsPerBatch)
		}

		logger.Debug("📦 [TX FLOW] TxsProcessor2: Retrieved %d transactions from pool (pool_size: %d->%d)",
			totalTxs, poolSizeBefore, poolSizeAfter)

		// Each Raft retry owns one bounded batch, so an accepted prefix is never retried
		// merely because a later piece encountered backpressure or a commit timeout.
		maxBytes := 0
		if raftfeed.Enabled() {
			maxBytes = raftfeed.MaxBatchBytes()
		}
		batches := splitForwardBatches(txs, maxTransactionsPerBatch, maxBytes)
		batchStart := 0
		for batchIndex, batchTxs := range batches {
			batchEnd := batchStart + len(batchTxs)
			batchNum := batchIndex + 1
			totalBatches := len(batches)
			startIndex := batchStart
			batchStart = batchEnd

			shouldLogBatch := totalTxs > maxTransactionsPerBatch && (batchNum == 1 || batchNum == totalBatches || batchNum%10 == 0)
			if shouldLogBatch {
				logger.Debug("   📋 Batch [%d/%d]: Processing %d transactions (indices %d-%d)",
					batchNum, totalBatches, len(batchTxs), startIndex, batchEnd-1)
			}

			bTransaction, err := transaction.MarshalTransactions(batchTxs)
			if err != nil {
				logger.Error("MarshalTransactions for batch %d: %v", batchNum, err)
				if bf.transactionProcessor != nil && bf.transactionProcessor.transactionPool != nil {
					bf.transactionProcessor.transactionPool.ReleaseInFlightWithDrainID(batchTxs, drainID)
				}
				continue
			}

			// FFI Path (forward directly to embedded Rust process)
			shouldLogSend := batchNum == 1 || batchNum == totalBatches
			if shouldLogSend {
				logger.Debug("📤 [TX FLOW] Sending batch [%d/%d]: %d transactions to Rust (size=%d bytes)",
					batchNum, totalBatches, len(batchTxs), len(bTransaction))
				logger.Debug("🔥 [PROFILING] GoSub: Sent batch of %d TXs to Rust FFI at UnixMilli: %d (batch %d/%d)",
					len(batchTxs), time.Now().UnixMilli(), batchNum, totalBatches)
			}

			// Gửi batch qua FFI hoặc Raft Feed
			batchAccepted := false
			for {
				if raftfeed.Enabled() {
					st := raftfeed.SubmitBatchStatus(bTransaction)
					if st == raftfeed.StatusAccepted {
						batchAccepted = true
						if shouldLogSend {
							logger.Debug("✅ [TX FLOW] Injected batch [%d/%d]: %d txs via Raft",
								batchNum, totalBatches, len(batchTxs))
						}
						break
					}
					if st == raftfeed.StatusTooLarge {
						logger.Error("❌ [TX FLOW] Batch [%d/%d] (%d txs) permanently rejected by Raft (too large). Dropping batch to prevent deadlock.",
							batchNum, totalBatches, len(batchTxs))
						if bf.transactionProcessor != nil && bf.transactionProcessor.transactionPool != nil {
							bf.transactionProcessor.transactionPool.ReleaseInFlightWithDrainID(batchTxs, drainID)
						}
						break
					}
					logger.Warn("⚠️  [TX FLOW] Failed to inject batch [%d/%d] (%d txs) to Raft (status=%d). Retrying...",
						batchNum, totalBatches, len(batchTxs), st)
					time.Sleep(100 * time.Millisecond)
					continue
				}

				success := batchSubmitter()(bTransaction)
				if success {
					batchAccepted = true
					if shouldLogSend {
						logger.Debug("✅ [TX FLOW] Injected batch [%d/%d]: %d txs via FFI (Zero-Copy)",
							batchNum, totalBatches, len(batchTxs))
					}
					break
				}
				logger.Warn("⚠️  [TX FLOW] Failed to inject batch [%d/%d] (%d txs) to FFI channel (pool full). Retrying...",
					batchNum, totalBatches, len(batchTxs))
				time.Sleep(100 * time.Millisecond)
			}

			if !batchAccepted {
				continue
			}

			// Reached only after the batch was ACCEPTED (the loop above exits solely on success). These steps used to sit
			// inside the retry loop after the `break`, so after commit 608b5195 they ran on every FAILED attempt and never on
			// success: the nonce cache was advanced for batches that were not forwarded, and never for batches that were, so
			// the next tick classified the sender's following nonces as "future" until the next commit.
			// (A "localNonceFloor" optimistic-advance step used to run
			// here, crediting this batch as forwarded the moment FFI
			// accepted it. Removed 2026-09-03 -- see ClearNoncesCache's
			// doc comment in tx_validator_pool_core.go for why: it
			// could permanently strand a sender if the batch didn't
			// fully land on-chain, which turned out to be a worse
			// failure mode than the narrow race it was meant to close.
			//
			// RE-ADDED 2026-09-11, deliberately NOT the same mechanism:
			// AdvanceNoncesCacheForForwarded writes into the SAME
			// noncesCache that ClearNoncesCache() already wipes wholesale
			// on every commit -- unlike the removed "floor" (a separate,
			// never-cleared value), a crash/restart before this batch
			// actually lands wipes noncesCache too (it's in-memory,
			// non-persistent), and even short of that, the very next
			// commit from ANY source self-corrects it via a fresh DB
			// read exactly like any other cache entry. The only residual
			// cost if this batch never lands is the same bounded,
			// self-healing staleness window every other cache-miss
			// already accepts -- not a permanent stranding. This is
			// safe specifically BECAUSE it targets what this earlier
			// attempt got wrong (see this file's own history above),
			// not because the underlying risk is zero.)
			bf.transactionProcessor.AdvanceNoncesCacheForForwarded(batchTxs)
			for _, tx := range batchTxs {
				tx_processor.GlobalTxTraceStore.UpdateTrace(tx.Hash(), "FORWARDED_TO_RUST", "Transaction batch forwarded to Rust consensus engine via FFI")
				if entry, ok := bf.transactionProcessor.env.GetTxHashConnEntry(tx.Hash()); ok {
					entry.SentToRustAt = time.Now()
					bf.transactionProcessor.env.StoreTxHashConnEntry(tx.Hash(), entry)
				}
			}
			// Pipeline stats: track TXs forwarded to Rust
			GlobalPipelineStats.IncrTxsForwarded(int64(len(batchTxs)))
			if bf.transactionProcessor != nil && bf.transactionProcessor.transactionPool != nil {
				bf.transactionProcessor.transactionPool.ReleaseInFlightWithDrainID(batchTxs, drainID)
			}
			// ── RUST CONSENSUS TIMER: stamp when last batch enters Rust ──────
			LastSendBatchTimeNano.Store(time.Now().UnixNano())
			LastSendBatchTxCount.Store(int64(totalTxs))
			// ─────────────────────────────────────────────────────────────────
			// PACING REMOVED: Bounded pipeline backpressure is already managed by Rust's Semaphore
			// and channel buffer. Artificially sleeping here starves consensus.
			/*
				pacingDelay := time.Duration(len(batchTxs)) * 2 * time.Microsecond
				if pacingDelay > 5*time.Millisecond {
					pacingDelay = 5 * time.Millisecond
				}
				if pacingDelay > 0 {
					time.Sleep(pacingDelay)
				}
			*/
		}
	}
}

// splitForwardBatches retains order and every input, bounding the encoded protobuf
// size as well as transaction count. Invalid or individually oversized inputs are
// isolated so rejecting one cannot discard valid neighbours. Admission normally
// rejects these before they reach the forwarder.
func splitForwardBatches(txs []types.Transaction, maxCount, maxBytes int) [][]types.Transaction {
	var batches [][]types.Transaction
	start, size := 0, 0
	for i, tx := range txs {
		txSize := 0
		invalid := false
		if maxBytes > 0 {
			raw, err := tx.Marshal()
			invalid = err != nil
			txSize = raftfeed.EncodedTxSize(len(raw))
		}
		if invalid || (maxBytes > 0 && txSize > maxBytes) {
			if start < i {
				batches = append(batches, txs[start:i])
			}
			batches = append(batches, txs[i:i+1])
			start, size = i+1, 0
			continue
		}
		if i > start && (i-start >= maxCount || (maxBytes > 0 && size+txSize > maxBytes)) {
			batches = append(batches, txs[start:i])
			start, size = i, 0
		}
		size += txSize
	}
	if start < len(txs) {
		batches = append(batches, txs[start:])
	}
	return batches
}
