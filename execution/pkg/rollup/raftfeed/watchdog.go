package raftfeed

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/pprof"
	"sort"
	"sync"
	"time"

	"github.com/hashicorp/raft"

	"github.com/meta-node-blockchain/meta-node/pkg/logger"
)

const (
	watchdogBaseTick     = 1 * time.Second
	watchdogMinTick      = 50 * time.Millisecond
	peerProbeTimeout     = 1 * time.Second
	tier1TransferTimeout = 2 * time.Second
)

type peerProbeResult struct {
	server raft.Server
	status Status
	ok     bool
}

// observeLeaderLoop listens for Raft leadership transitions and runs the configured OnBecomeLeader hook.
func (n *Node) observeLeaderLoop() {
	if n.raft == nil {
		return
	}
	wasLeader := false
	if n.IsLeader() {
		wasLeader = true
		n.invokeBecomeLeader()
	}
	ch := n.raft.LeaderCh()
	for {
		select {
		case <-n.stop:
			return
		case isLeader, ok := <-ch:
			if !ok {
				return
			}
			if isLeader && !wasLeader {
				n.invokeBecomeLeader()
			}
			wasLeader = isLeader
		}
	}
}

func (n *Node) invokeBecomeLeader() {
	if fn := n.becomeLeaderHook(); fn != nil {
		go fn()
	}
}

func (n *Node) watchdogTickInterval() time.Duration {
	tick := watchdogBaseTick
	if n.cfg.LeaderStallTimeoutMs > 0 {
		stall := time.Duration(n.cfg.LeaderStallTimeoutMs) * time.Millisecond
		if quarter := stall / 4; quarter < tick {
			tick = quarter
		}
	}
	if n.cfg.FollowerStallAlertSec > 0 {
		alertDur := time.Duration(n.cfg.FollowerStallAlertSec) * time.Second
		if half := alertDur / 2; half < tick {
			tick = half
		}
	}
	if tick < watchdogMinTick {
		tick = watchdogMinTick
	}
	return tick
}

// stallWatchdogLoop monitors execution durability on both leader and followers:
//   - On a leader whose execution stalls (or lags chronically behind healthy peers), it performs
//     a 2-tier No-Crash failover: Tier 1 LeadershipTransferToServer without drain(), Tier 2
//     clean raft.Shutdown() + node isolation + goroutine dump (never fatal/crash).
//   - On a follower whose execution stalls on committed entries, it updates FollowerStalledSeconds
//     and emits an escalating operator alert with a goroutine dump after FollowerStallAlertSec.
func (n *Node) stallWatchdogLoop() {
	if n.raft == nil {
		return
	}
	tick := n.watchdogTickInterval()
	ticker := time.NewTicker(tick)
	defer ticker.Stop()

	now := n.now()
	lastApplied := n.raft.AppliedIndex()
	lastDurable := n.currentDurable()
	lastProgressAt := now
	wasLeader := n.IsLeader()
	var (
		lastStepDownAt    time.Time
		lagStartAt        time.Time
		followerStallFrom time.Time
		lastFollowerAlert time.Time
	)

	for {
		select {
		case <-n.stop:
			return
		case <-ticker.C:
		}
		if n.isolated.Load() || n.failed.Load() {
			return
		}

		now = n.now()
		isLeader := n.raft.State() == raft.Leader
		curApplied := n.raft.AppliedIndex()
		curDurable := n.currentDurable()

		// Reset leader timers on entering leadership so a newly elected leader gets a full grace window.
		if isLeader && !wasLeader {
			lastProgressAt = now
			lagStartAt = time.Time{}
		}
		wasLeader = isLeader

		progressed := curApplied > lastApplied || curDurable > lastDurable
		if progressed {
			lastApplied = curApplied
			lastDurable = curDurable
			lastProgressAt = now
		}

		if !isLeader {
			lagStartAt = time.Time{}
			n.trackFollowerStall(now, progressed, curApplied, curDurable, &followerStallFrom, &lastFollowerAlert)
			continue
		}

		// Reset follower stall counter while acting as leader.
		followerStallFrom = time.Time{}
		lastFollowerAlert = time.Time{}
		n.metrics.FollowerStalledSeconds.Store(0)

		stallTimeout := time.Duration(n.cfg.LeaderStallTimeoutMs) * time.Millisecond
		lagEnabled := n.cfg.LeaderLagBlocks > 0 && n.cfg.LeaderLagSec > 0
		if n.cfg.LeaderStallTimeoutMs <= 0 && !lagEnabled {
			continue
		}

		hasPendingWork := n.hasPendingExecutionWork(curApplied, curDurable)
		// Reset the stall clock whenever there is no pending work so the timeout only measures
		// the duration of an actual stall, not idle time before work arrived. This runs before the
		// snapshot gate so an idle period spent snapshotting is not counted as a stall either.
		if !hasPendingWork {
			lastProgressAt = now
		}

		// Never step down while snapshots are explicitly held by an operator (bounded: the hold expires).
		// A running FSM snapshot is NOT a reason to skip: it waits for durable to catch up, so a healthy one
		// shows durable progress (which resets the stall clock above), while one stuck behind a hung pipeline
		// never finishes and must not block failover forever.
		if n.snapHold.Load() {
			lagStartAt = time.Time{}
			continue
		}
		stallReady := n.cfg.LeaderStallTimeoutMs > 0 && hasPendingWork && now.Sub(lastProgressAt) >= stallTimeout
		if !stallReady && !lagEnabled {
			continue
		}

		minCooldown := time.Duration(n.cfg.StepDownMinIntervalSec) * time.Second
		if minCooldown > 0 && !lastStepDownAt.IsZero() && now.Sub(lastStepDownAt) < minCooldown {
			continue
		}

		peers := n.probeVoterPeers()
		voters := n.voterServers()
		quorum := len(voters)/2 + 1
		// Re-read applied/durable after the network round-trip so we compare peers against
		// the most current local state, not a sample taken before probing.
		postApplied := n.raft.AppliedIndex()
		postDurable := n.currentDurable()
		if postApplied > curApplied || postDurable > curDurable {
			// Progress happened while probing: not stalled. The chronic-lag check still runs, since it exists
			// precisely for a leader that keeps progressing but too slowly.
			lastApplied = postApplied
			lastDurable = postDurable
			lastProgressAt = now
			stallReady = false
			if !lagEnabled {
				continue
			}
		}
		healthy, ahead, lagTarget := evaluatePeerHealth(peers, postApplied, postDurable, uint64(n.cfg.LeaderLagBlocks))
		if healthy < quorum {
			lagStartAt = time.Time{}
			continue
		}

		var target *raft.Server
		var reason string
		allowTier2 := false
		if stallReady && ahead != nil {
			s := ahead.server
			target = &s
			allowTier2 = true
			reason = fmt.Sprintf("execution stalled for %v (applied=%d durable=%d, target %s applied=%d durable=%d)",
				now.Sub(lastProgressAt).Round(time.Millisecond), postApplied, postDurable, ahead.server.ID, ahead.status.AppliedIndex, ahead.status.LastBlock)
		} else if lagEnabled && lagTarget != nil {
			if lagStartAt.IsZero() {
				lagStartAt = now
			}
			lagWin := time.Duration(n.cfg.LeaderLagSec) * time.Second
			if now.Sub(lagStartAt) >= lagWin {
				s := lagTarget.server
				target = &s
				reason = fmt.Sprintf("chronic lag >= %d blocks for %v (durable=%d, target %s durable=%d)",
					n.cfg.LeaderLagBlocks, now.Sub(lagStartAt).Round(time.Millisecond), postDurable, lagTarget.server.ID, lagTarget.status.LastBlock)
			}
		} else {
			lagStartAt = time.Time{}
		}

		if target == nil {
			continue
		}

		lastStepDownAt = now
		lagStartAt = time.Time{}
		n.failoverLeaderNoCrash(*target, reason, allowTier2, now)
		// Refresh progress baseline so any immediate re-check has clean state.
		lastApplied = n.raft.AppliedIndex()
		lastDurable = n.currentDurable()
		lastProgressAt = n.now()
	}
}

func (n *Node) currentDurable() uint64 {
	if n.durable == nil {
		return 0
	}
	return n.durable()
}

func (n *Node) hasPendingExecutionWork(curApplied, curDurable uint64) bool {
	if len(n.proposeQ) > 0 || len(n.inflight) > 0 {
		return true
	}
	if n.fsm != nil && (n.fsm.applyingSink.Load() || n.fsm.deliveredAtomic.Load() > curDurable) {
		return true
	}
	if n.raft != nil && n.raft.LastIndex() > curApplied {
		return true
	}
	return false
}

func (n *Node) trackFollowerStall(now time.Time, progressed bool, curApplied, curDurable uint64, stallFrom, lastAlert *time.Time) {
	if progressed {
		*stallFrom = time.Time{}
		*lastAlert = time.Time{}
		n.metrics.FollowerStalledSeconds.Store(0)
		return
	}
	commitIdx := n.raft.CommitIndex()
	stalled := commitIdx > curApplied ||
		(n.fsm != nil && (n.fsm.applyingSink.Load() || n.fsm.deliveredAtomic.Load() > curDurable))
	if !stalled {
		*stallFrom = time.Time{}
		*lastAlert = time.Time{}
		n.metrics.FollowerStalledSeconds.Store(0)
		return
	}
	if stallFrom.IsZero() {
		*stallFrom = now
	}
	elapsed := now.Sub(*stallFrom)
	if elapsed < 0 {
		elapsed = 0
	}
	n.metrics.FollowerStalledSeconds.Store(uint64(elapsed / time.Second))

	if n.cfg.FollowerStallAlertSec > 0 {
		alertWin := time.Duration(n.cfg.FollowerStallAlertSec) * time.Second
		if elapsed >= alertWin && (lastAlert.IsZero() || now.Sub(*lastAlert) >= alertWin) {
			*lastAlert = now
			dumpPath := n.dumpGoroutines("follower-stall", now)
			msg := fmt.Sprintf("🚨 [RAFT-WATCHDOG] follower %s execution stalled for %v (applied=%d commit=%d durable=%d, dump=%s)",
				n.cfg.NodeID, elapsed.Round(time.Second), curApplied, commitIdx, curDurable, dumpPath)
			logger.Error("%s", msg)
			n.emitAlert(msg)
		}
	}
}

func (n *Node) voterServers() []raft.Server {
	var voters []raft.Server
	for _, s := range n.servers() {
		if s.Suffrage == raft.Voter {
			voters = append(voters, s)
		}
	}
	return voters
}

func (n *Node) probeVoterPeers() []peerProbeResult {
	var others []raft.Server
	for _, s := range n.voterServers() {
		if string(s.ID) != n.cfg.NodeID {
			others = append(others, s)
		}
	}
	if len(others) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), peerProbeTimeout)
	defer cancel()

	out := make([]peerProbeResult, len(others))
	var wg sync.WaitGroup
	for i, s := range others {
		wg.Add(1)
		go func(idx int, srv raft.Server) {
			defer wg.Done()
			st, err := n.peerStatusCtx(ctx, srv.ID)
			out[idx] = peerProbeResult{
				server: srv,
				status: st,
				ok:     err == nil,
			}
		}(i, s)
	}
	wg.Wait()
	return out
}

func isAheadPeer(ps Status, curApplied, curDurable uint64) bool {
	return ps.AppliedIndex > curApplied || ps.LastBlock > curDurable
}

func comparePeerProgress(a, b peerProbeResult) int {
	if a.status.LastBlock != b.status.LastBlock {
		if a.status.LastBlock > b.status.LastBlock {
			return 1
		}
		return -1
	}
	if a.status.AppliedIndex != b.status.AppliedIndex {
		if a.status.AppliedIndex > b.status.AppliedIndex {
			return 1
		}
		return -1
	}
	if a.server.ID < b.server.ID {
		return 1
	}
	if a.server.ID > b.server.ID {
		return -1
	}
	return 0
}

func evaluatePeerHealth(peers []peerProbeResult, curApplied, curDurable, lagBlocks uint64) (healthyCount int, bestAhead *peerProbeResult, bestLag *peerProbeResult) {
	var healthy []peerProbeResult
	for _, p := range peers {
		if !p.ok || p.status.Failed || p.status.Draining {
			continue
		}
		healthyCount++
		healthy = append(healthy, p)
	}
	sort.Slice(healthy, func(i, j int) bool {
		return comparePeerProgress(healthy[i], healthy[j]) > 0
	})
	for i := range healthy {
		p := healthy[i]
		if bestAhead == nil && isAheadPeer(p.status, curApplied, curDurable) {
			cp := p
			bestAhead = &cp
		}
		if lagBlocks > 0 && bestLag == nil && p.status.LastBlock >= curDurable+lagBlocks {
			cp := p
			bestLag = &cp
		}
	}
	return healthyCount, bestAhead, bestLag
}

func (n *Node) failoverLeaderNoCrash(target raft.Server, reason string, allowTier2 bool, now time.Time) {
	// Reject new batches while transferring; do NOT call n.drain(), because a hung Sink/FSM would block it.
	n.draining.Store(true)
	logger.Warn("⚠️ [RAFT-WATCHDOG] leader %s attempting Tier-1 transfer to %s: %s", n.cfg.NodeID, target.ID, reason)

	errCh := make(chan error, 1)
	ftr := n.raft.LeadershipTransferToServer(target.ID, target.Address)
	go func() {
		errCh <- ftr.Error()
	}()

	deadline := time.NewTimer(tier1TransferTimeout)
	defer deadline.Stop()
	poll := time.NewTicker(adminPoll)
	defer poll.Stop()

	var transferErr error
	transferDone := false
	for !transferDone {
		if n.raft.State() != raft.Leader {
			break
		}
		select {
		case <-n.stop:
			n.draining.Store(false)
			return
		case transferErr = <-errCh:
			transferDone = true
		case <-deadline.C:
			transferDone = true
		case <-poll.C:
		}
	}

	if n.raft.State() != raft.Leader {
		n.draining.Store(false)
		n.metrics.AutoStepDownCount.Add(1)
		msg := fmt.Sprintf("⚠️ [RAFT-WATCHDOG] leader %s stepped down cleanly to %s (%s)", n.cfg.NodeID, target.ID, reason)
		logger.Warn("%s", msg)
		n.emitAlert(msg)
		return
	}

	if !shouldEnterTier2(allowTier2, transferErr) {
		n.draining.Store(false)
		logger.Warn("⚠️ [RAFT-WATCHDOG] leader %s Tier-1 transfer did not complete (err=%v, allowTier2=%v); keeping replica active (%s)",
			n.cfg.NodeID, transferErr, allowTier2, reason)
		return
	}

	// Tier 2 (Fallback for stalled leader only, NO CRASH):
	// Record metrics, dump goroutines, and alert BEFORE Shutdown() because Shutdown().Error()
	// waits for runFSM which may be blocked inside `f.sink <- blk` until Node.Stop() closes f.stop.
	n.isolated.Store(true)
	dumpPath := n.dumpGoroutines("leader-isolate", now)
	n.metrics.AutoIsolateCount.Add(1)
	msg := fmt.Sprintf("🚨 [RAFT-WATCHDOG] leader %s Tier-1 transfer failed (err=%v); isolated Raft without crashing (%s, dump=%s)",
		n.cfg.NodeID, transferErr, reason, dumpPath)
	logger.Error("%s", msg)
	n.emitAlert(msg)

	shutFuture := n.raft.Shutdown()
	go func() {
		if err := shutFuture.Error(); err != nil && !errors.Is(err, raft.ErrRaftShutdown) {
			logger.Warn("⚠️ [RAFT-WATCHDOG] raft shutdown after isolate exited with: %v", err)
		}
	}()
}

func shouldEnterTier2(allowTier2 bool, transferErr error) bool {
	return allowTier2 && !errors.Is(transferErr, raft.ErrLeadershipTransferInProgress)
}

func (n *Node) dumpGoroutines(prefix string, now time.Time) string {
	if n.cfg.DataDir == "" {
		return ""
	}
	path := filepath.Join(n.cfg.DataDir, fmt.Sprintf("watchdog-%s-%s-%d.txt", prefix, n.cfg.NodeID, now.UnixMilli()))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		logger.Warn("⚠️ [RAFT-WATCHDOG] failed to create goroutine dump %s: %v", path, err)
		return ""
	}
	defer f.Close()
	if err := pprof.Lookup("goroutine").WriteTo(f, 2); err != nil {
		logger.Warn("⚠️ [RAFT-WATCHDOG] failed to write goroutine dump %s: %v", path, err)
		return ""
	}
	return path
}
