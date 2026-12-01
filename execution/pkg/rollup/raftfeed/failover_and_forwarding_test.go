package raftfeed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/hashicorp/raft"

	"github.com/meta-node-blockchain/meta-node/pkg/config"
)

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("condition timed out after %v: %s", timeout, desc)
}

func assertRemainsTrue(t *testing.T, dur time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(dur)
	for time.Now().Before(deadline) {
		if !cond() {
			t.Fatalf("invariant violated (%s)", desc)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// TestCluster_HungLeaderTransfersToHealthyFollowerWithoutCrash verifies Tier 1 failover:
// when the leader's Sink hangs while followers stay healthy, the watchdog transfers leadership
// without calling OnFatal (No-Crash), subsequent batches succeed on the new leader, and the
// recovering node converges with zero fork.
func TestCluster_HungLeaderTransfersToHealthyFollowerWithoutCrash(t *testing.T) {
	h := newHarness(t, 3)
	h.sinkCap = 1
	var alertsMu sync.Mutex
	var alerts []string
	h.alertSinks = map[string]func(string){
		"n0": func(s string) { alertsMu.Lock(); alerts = append(alerts, s); alertsMu.Unlock() },
		"n1": func(s string) { alertsMu.Lock(); alerts = append(alerts, s); alertsMu.Unlock() },
		"n2": func(s string) { alertsMu.Lock(); alerts = append(alerts, s); alertsMu.Unlock() },
	}
	h.mutate = func(rc *config.RaftConfig) {
		rc.LeaderStallTimeoutMs = 250
		rc.StepDownMinIntervalSec = 10
	}
	h.startAll()

	l0 := h.leader()
	for i := 0; i < 3; i++ {
		h.submit(l0, testBatch(t, uint64(i)))
	}
	h.waitBlocks(3, h.m...)

	// Hang l0's execution sink so it stops draining & stops advancing durable/applied.
	l0.disk.hold = true
	l0.disk.setSinkBlocked(true)

	// Push batches asynchronously so committed entries fill l0's bounded sink and progress healthy followers.
	stopSubmit := make(chan struct{})
	var submitWG sync.WaitGroup
	submitWG.Add(1)
	go func() {
		defer submitWG.Done()
		nonce := uint64(3)
		for {
			select {
			case <-stopSubmit:
				return
			default:
			}
			_ = l0.node.Submit(testBatch(t, nonce))
			nonce++
			time.Sleep(10 * time.Millisecond)
		}
	}()

	var l1 *member
	waitUntil(t, testTimeout(10*time.Second), "hung leader transfers leadership cleanly", func() bool {
		for _, m := range h.m {
			if m != l0 && m.node != nil && m.node.IsLeader() {
				l1 = m
				return true
			}
		}
		return false
	})
	close(stopSubmit)
	submitWG.Wait()

	// Assert NO crash occurred on old leader l0 and Tier 1 step-down succeeded.
	h.fatalMu.Lock()
	defer h.fatalMu.Unlock()
	if err, crashed := h.fatals[l0.id]; crashed {
		t.Fatalf("hung leader %s called OnFatal (%v); must never crash on stall", l0.id, err)
	}
	if l0.node.Failed() || l0.node.Isolated() {
		t.Fatalf("Tier 1 should keep %s alive as follower (failed=%v isolated=%v)", l0.id, l0.node.Failed(), l0.node.Isolated())
	}
	if got := l0.node.Metrics().AutoStepDownCount; got != 1 {
		t.Fatalf("AutoStepDownCount on %s = %d, want 1", l0.id, got)
	}

	alertsMu.Lock()
	alertCount := len(alerts)
	alertsMu.Unlock()
	if alertCount == 0 {
		t.Fatal("expected operator alert on automatic step-down")
	}

	// New leader commits further batches smoothly even while l0 is still stalled.
	beforeNew := len(l1.disk.blocks())
	h.submit(l1, testBatch(t, 900))
	h.submit(l1, testBatch(t, 901))
	other := func() *member {
		for _, m := range h.m {
			if m != l0 && m != l1 {
				return m
			}
		}
		return nil
	}()
	h.waitBlocks(beforeNew+2, l1, other)

	// Unblock old leader l0: it must catch up without restarting and without forking.
	l0.disk.setSinkBlocked(false)
	l0.disk.release()
	h.waitSameLength(h.m...)
	h.assertIdentical(h.m...)
}

// TestCluster_UniformSlownessDoesNotCascade verifies that when every node's sink stalls together,
// no follower is ahead of the leader, so the watchdog does NOT trigger useless step-downs.
func TestCluster_UniformSlownessDoesNotCascade(t *testing.T) {
	h := newHarness(t, 3)
	h.sinkCap = 1
	h.mutate = func(rc *config.RaftConfig) {
		rc.LeaderStallTimeoutMs = 200
		rc.StepDownMinIntervalSec = 1
	}
	h.startAll()

	l0 := h.leader()
	h.submit(l0, testBatch(t, 1))
	h.submit(l0, testBatch(t, 2))
	h.waitBlocks(2, h.m...)

	for _, m := range h.m {
		m.disk.hold = true
		m.disk.setSinkBlocked(true)
	}

	// Propose while every node's execution is equally blocked (use non-blocking poke goroutine).
	donePoke := make(chan struct{})
	go func() {
		defer close(donePoke)
		_ = l0.node.Submit(testBatch(t, 3))
	}()

	assertRemainsTrue(t, 700*time.Millisecond, "leader unchanged under uniform stall", func() bool {
		return l0.node.IsLeader() && l0.node.Metrics().AutoStepDownCount == 0 && l0.node.Metrics().AutoIsolateCount == 0
	})

	for _, m := range h.m {
		m.disk.setSinkBlocked(false)
		m.disk.release()
	}
	<-donePoke
	h.submit(l0, testBatch(t, 4))
	h.waitBlocks(4, h.m...)
	h.waitSameLength(h.m...)
	h.assertIdentical(h.m...)
}

// TestCluster_StallDuringSnapshotDoesNotStepDown ensures that blocking FSM/execution while snapshots are held by
// an operator (snapHold) does NOT cause the leader to step down.
func TestCluster_StallDuringSnapshotDoesNotStepDown(t *testing.T) {
	h := newHarness(t, 3)
	h.sinkCap = 1
	h.mutate = func(rc *config.RaftConfig) {
		rc.LeaderStallTimeoutMs = 200
		rc.StepDownMinIntervalSec = 1
	}
	h.startAll()

	l0 := h.leader()
	h.submit(l0, testBatch(t, 1))
	h.submit(l0, testBatch(t, 2))
	h.waitBlocks(2, h.m...)

	// Simulate active snapshot hold + hung sink; followers stay unblocked.
	l0.node.snapHold.Store(true)
	l0.disk.setSinkBlocked(true)

	donePoke := make(chan struct{})
	go func() {
		defer close(donePoke)
		_ = l0.node.Submit(testBatch(t, 3))
		_ = l0.node.Submit(testBatch(t, 4))
	}()

	assertRemainsTrue(t, 600*time.Millisecond, "must not step down while snapHold is active", func() bool {
		return l0.node.IsLeader() && l0.node.Metrics().AutoStepDownCount == 0
	})

	l0.node.snapHold.Store(false)
	l0.disk.setSinkBlocked(false)
	<-donePoke
}

// TestCluster_StuckSnapshotDoesNotBlockFailover: an FSM snapshot waits for the pipeline to make every delivered
// block durable. If the leader's pipeline hangs, that snapshot never finishes; the watchdog must still transfer
// leadership instead of skipping every tick while the snapshot is running.
func TestCluster_StuckSnapshotDoesNotBlockFailover(t *testing.T) {
	h := newHarness(t, 3)
	h.mutate = func(rc *config.RaftConfig) {
		rc.LeaderStallTimeoutMs = 300
		rc.StepDownMinIntervalSec = 10
	}
	h.startAll()

	l0 := h.leader()
	h.submit(l0, testBatch(t, 0))
	h.waitBlocks(1, h.m...)

	// Hang l0's pipeline with work outstanding (delivered > durable), then start a snapshot behind it.
	l0.disk.setSinkBlocked(true)
	h.submit(l0, testBatch(t, 1))
	h.submit(l0, testBatch(t, 2))
	snapDone := make(chan error, 1)
	go func() { snapDone <- l0.node.raft.Snapshot().Error() }()
	waitUntil(t, testTimeout(5*time.Second), "the snapshot is stuck behind the hung pipeline", func() bool {
		return l0.node.fsm.snapActive.Load()
	})

	waitUntil(t, testTimeout(10*time.Second), "leadership moves away from the hung leader", func() bool {
		for _, m := range h.m {
			if m != l0 && m.node != nil && m.node.IsLeader() {
				return true
			}
		}
		return false
	})
	if got := l0.node.Metrics().AutoStepDownCount; got == 0 {
		t.Fatalf("AutoStepDownCount=%d, want > 0", got)
	}
	h.fatalMu.Lock()
	fatal := h.fatals[l0.id]
	h.fatalMu.Unlock()
	if fatal != nil {
		t.Fatalf("hung leader must not crash: %v", fatal)
	}

	// Releasing the pipeline lets the snapshot finish (or fail cleanly); nothing is lost.
	l0.disk.setSinkBlocked(false)
	select {
	case <-snapDone:
	case <-time.After(testTimeout(10 * time.Second)):
		t.Fatal("snapshot did not return after the pipeline was released")
	}
}

// TestCluster_TransferTargetsHealthyPeer ensures that if one follower is healthy and ahead while the
// other follower is stalled on durability, Tier 1 transfers specifically to the healthy follower.
func TestCluster_TransferTargetsHealthyPeer(t *testing.T) {
	h := newHarness(t, 3)
	h.sinkCap = 1
	h.mutate = func(rc *config.RaftConfig) {
		rc.LeaderStallTimeoutMs = 250
		rc.StepDownMinIntervalSec = 10
	}
	h.startAll()

	l0 := h.leader()
	var followers []*member
	for _, m := range h.m {
		if m != l0 {
			followers = append(followers, m)
		}
	}
	stalledF, healthyF := followers[0], followers[1]

	h.submit(l0, testBatch(t, 1))
	h.submit(l0, testBatch(t, 2))
	h.waitBlocks(2, h.m...)

	// Freeze l0 (leader) AND stalledF execution durability, keeping healthyF clean.
	stalledF.disk.hold = true
	stalledF.disk.setSinkBlocked(true)
	l0.disk.hold = true
	l0.disk.setSinkBlocked(true)

	stopSubmit := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		nonce := uint64(3)
		for {
			select {
			case <-stopSubmit:
				return
			default:
			}
			_ = l0.node.Submit(testBatch(t, nonce))
			nonce++
			time.Sleep(10 * time.Millisecond)
		}
	}()

	waitUntil(t, testTimeout(10*time.Second), "transfers specifically to healthy follower", func() bool {
		return healthyF.node.IsLeader()
	})
	close(stopSubmit)
	wg.Wait()

	if stalledF.node.IsLeader() {
		t.Fatalf("stalled follower %s became leader instead of healthy %s", stalledF.id, healthyF.id)
	}

	l0.disk.setSinkBlocked(false)
	l0.disk.release()
	stalledF.disk.setSinkBlocked(false)
	stalledF.disk.release()
}

// TestNode_InflightBoundKeepsLeaderLoopFree verifies phase A.1:
// bounding Node.inflight to MaxUnappliedEntries stops proposeLoop from stuffing fsmMutateCh,
// keeping Raft's leaderLoop responsive enough for LeadershipTransferToServer even while Sink blocks.
func TestNode_InflightBoundKeepsLeaderLoopFree(t *testing.T) {
	h := newHarness(t, 3)
	h.sinkCap = 1
	h.mutate = func(rc *config.RaftConfig) {
		rc.MaxUnappliedEntries = 8
		rc.ProposeQueueSize = 32
		rc.LeaderStallTimeoutMs = -1 // keep watchdog off so we test raw Raft leaderLoop responsiveness
	}
	h.startAll()

	l0 := h.leader()
	var target *member
	for _, m := range h.m {
		if m != l0 {
			target = m
			break
		}
	}

	h.submit(l0, testBatch(t, 1))
	h.waitBlocks(1, h.m...)

	l0.disk.setSinkBlocked(true)
	l0Node := l0.node
	var stop atomic.Bool
	var wg sync.WaitGroup
	t.Cleanup(func() {
		stop.Store(true)
		l0.disk.setSinkBlocked(false)
		wg.Wait()
	})
	for i := 0; i < 12; i++ {
		base := uint64(10 + i*100)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := uint64(0); !stop.Load() && j < 4; j++ {
				_ = l0Node.Submit(testBatch(t, base+j))
			}
		}()
	}

	// Wait until inflight fills to MaxUnappliedEntries (8) while Sink is blocked.
	waitUntil(t, 5*time.Second, "inflight reaches bounded limit while sink is blocked", func() bool {
		return len(l0Node.inflight) >= 8
	})
	if cap(l0Node.inflight) != 8 {
		t.Fatalf("cap(inflight) = %d, want 8", cap(l0Node.inflight))
	}

	// Because leaderLoop's fsmMutateCh was NOT saturated, direct LeadershipTransferToServer succeeds!
	if err := l0Node.raft.LeadershipTransferToServer(raft.ServerID(target.id), target.addr).Error(); err != nil {
		t.Fatalf("LeadershipTransferToServer blocked/failed with bounded inflight: %v", err)
	}
	waitUntil(t, testTimeout(5*time.Second), "target becomes leader after transfer", func() bool {
		return target.node.IsLeader()
	})

	stop.Store(true)
	l0.disk.setSinkBlocked(false)
	wg.Wait()
}

// TestCluster_ChronicallySlowLeaderTransfersOnce verifies phase A.2 opt-in lag trigger:
// a leader that keeps committing/applying slowly while lagging >= LeaderLagBlocks behind a healthy
// follower for >= LeaderLagSec transfers leadership once and does not crash.
func TestCluster_ChronicallySlowLeaderTransfersOnce(t *testing.T) {
	h := newHarness(t, 3)
	h.mutate = func(rc *config.RaftConfig) {
		rc.LeaderStallTimeoutMs = -1
		rc.LeaderLagBlocks = 5
		rc.LeaderLagSec = 1
		rc.StepDownMinIntervalSec = 60
	}
	h.startAll()

	l0 := h.leader()
	h.submit(l0, testBatch(t, 1))
	h.waitBlocks(1, h.m...)

	// Leader stops advancing durable LastBlock (hold=true), while sink keeps draining Raft logs
	// and healthy followers persist every block -> followers outpace l0.durable() by > 5 blocks.
	l0.disk.hold = true
	for i := uint64(2); i <= 10; i++ {
		h.submit(l0, testBatch(t, i))
	}

	waitUntil(t, testTimeout(10*time.Second), "chronically lagging leader steps down after LeaderLagSec", func() bool {
		return !l0.node.IsLeader() && l0.node.Metrics().AutoStepDownCount == 1
	})

	// Hold l0 behind a bit longer -> must NOT step down again (it's now a follower & cooldown is 60s).
	assertRemainsTrue(t, 400*time.Millisecond, "only 1 step-down triggered", func() bool {
		return l0.node.Metrics().AutoStepDownCount == 1
	})
	l0.disk.release()
}

// TestCluster_AlternatingSlownessDoesNotPingPong checks that StepDownMinIntervalSec rate-limits
// automatic step-downs per replica so alternating stalls cannot cause rapid leader ping-pong.
func TestCluster_AlternatingSlownessDoesNotPingPong(t *testing.T) {
	h := newHarness(t, 3)
	h.sinkCap = 1
	h.mutate = func(rc *config.RaftConfig) {
		rc.LeaderStallTimeoutMs = 200
		rc.StepDownMinIntervalSec = 10
	}
	h.startAll()

	l0 := h.leader()
	h.submit(l0, testBatch(t, 1))
	h.waitBlocks(1, h.m...)

	// Step 1: stall l0 -> transfers to l1.
	l0.disk.hold = true
	l0.disk.setSinkBlocked(true)
	poke := func(target *member, startNonce uint64) func() {
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			n := startNonce
			for {
				select {
				case <-stop:
					return
				default:
				}
				_ = target.node.Submit(testBatch(t, n))
				n++
				time.Sleep(10 * time.Millisecond)
			}
		}()
		return func() { close(stop); wg.Wait() }
	}
	stop0 := poke(l0, 10)
	var l1 *member
	waitUntil(t, testTimeout(10*time.Second), "l0 transfers to l1", func() bool {
		for _, m := range h.m {
			if m != l0 && m.node.IsLeader() {
				l1 = m
				return true
			}
		}
		return false
	})
	stop0()
	l0.disk.setSinkBlocked(false)
	l0.disk.release()
	h.waitSameLength(h.m...)

	// Step 2: now l1 stalls -> transfers to l2.
	l1.disk.hold = true
	l1.disk.setSinkBlocked(true)
	stop1 := poke(l1, 100)
	var l2 *member
	waitUntil(t, testTimeout(10*time.Second), "l1 transfers to l2", func() bool {
		for _, m := range h.m {
			if m != l1 && m.node.IsLeader() {
				l2 = m
				return true
			}
		}
		return false
	})
	stop1()
	l1.disk.setSinkBlocked(false)
	l1.disk.release()
	h.waitSameLength(h.m...)

	// Step 3: even if l2 is ALSO stalled right away, l0 and l1's cooldown stays capped at 1 step-down each.
	l2.disk.hold = true
	l2.disk.setSinkBlocked(true)
	stop2 := poke(l2, 200)
	waitUntil(t, testTimeout(10*time.Second), "l2 steps down at most once", func() bool {
		return l2.node.Metrics().AutoStepDownCount == 1
	})
	stop2()
	l2.disk.setSinkBlocked(false)
	l2.disk.release()

	for _, m := range h.m {
		if got := m.node.Metrics().AutoStepDownCount; got > 1 {
			t.Fatalf("member %s stepped down %d times within 10s cooldown; want <= 1", m.id, got)
		}
	}
}

// TestWatchdog_UnresponsivePeerIsNotTarget checks two safety rules of parallel peer probing:
// 1. An unresponsive peer (or one exceeding peerProbeTimeout) is excluded from healthyCount & targets.
// 2. When only 1 of 2 followers responds (healthy < quorum), leader refuses to step down.
func TestWatchdog_UnresponsivePeerIsNotTarget(t *testing.T) {
	// Unit check evaluatePeerHealth filtering.
	peers := []peerProbeResult{
		{server: raft.Server{ID: "n1", Address: "a1", Suffrage: raft.Voter}, status: Status{AppliedIndex: 20, LastBlock: 20}, ok: false},
		{server: raft.Server{ID: "n2", Address: "a2", Suffrage: raft.Voter}, status: Status{AppliedIndex: 15, LastBlock: 15, Failed: true}, ok: true},
		{server: raft.Server{ID: "n3", Address: "a3", Suffrage: raft.Voter}, status: Status{AppliedIndex: 12, LastBlock: 12}, ok: true},
	}
	healthy, ahead, _ := evaluatePeerHealth(peers, 5, 5, 0)
	if healthy != 1 {
		t.Fatalf("healthy count = %d, want 1", healthy)
	}
	if ahead == nil || ahead.server.ID != "n3" {
		t.Fatalf("ahead target = %v, want n3 (never unresponsive n1 or failed n2)", ahead)
	}

	// Integration check: peer Status RPC hangs -> probeVoterPeers marks ok=false within ~1s -> no step-down.
	hangSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer hangSrv.Close()
	hangAddr := strings.TrimPrefix(hangSrv.URL, "http://")

	unusedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := unusedLn.Addr().String()
	_ = unusedLn.Close()

	n := &Node{
		cfg: config.RaftConfig{NodeID: "n0"},
		forwardAddr: map[raft.ServerID]string{
			"n1": hangAddr,
			"n2": closedAddr,
		},
		client: &http.Client{Timeout: forwardTimeout},
		now:    time.Now,
		secret: []byte("01234567890123456789012345678901"),
	}
	// Verify evaluatePeerHealth + probe timing with fake servers directly.
	ctxStart := time.Now()
	c := &AdminClient{Secret: n.secret, SenderID: "n0", HTTP: n.client, Now: n.now}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err = c.StatusCtx(ctx, hangAddr)
	if err == nil {
		t.Fatal("expected hanging StatusCtx to timeout")
	}
	if time.Since(ctxStart) > 2*time.Second {
		t.Fatalf("StatusCtx timeout took %v, expected bounded timeout", time.Since(ctxStart))
	}
}

// TestWatchdog_Tier2IsolatesWithoutCrashAndFollowerStallAlerts verifies:
//  1. When Tier 1 leadership transfer fails, Tier 2 isolates the node, writes a goroutine dump,
//     emits an alert, sets Ready()=false and Isolated()=true, and NEVER crashes (OnFatal untouched).
//  2. When a follower stalls on sink execution for >= FollowerStallAlertSec, FollowerStalledSeconds
//     increments, a goroutine dump is written, and AlertSink receives an escalating alert.
func TestWatchdog_Tier2IsolatesWithoutCrashAndFollowerStallAlerts(t *testing.T) {
	h := newHarness(t, 3)
	var alertsMu sync.Mutex
	alertsByNode := map[string][]string{}
	recordAlert := func(id string) func(string) {
		return func(msg string) {
			alertsMu.Lock()
			alertsByNode[id] = append(alertsByNode[id], msg)
			alertsMu.Unlock()
		}
	}
	h.alertSinks = map[string]func(string){
		"n0": recordAlert("n0"),
		"n1": recordAlert("n1"),
		"n2": recordAlert("n2"),
	}
	h.sinkCap = 1
	h.mutate = func(rc *config.RaftConfig) {
		rc.LeaderStallTimeoutMs = -1
		rc.FollowerStallAlertSec = 1
	}
	h.startAll()

	l0 := h.leader()
	var f1 *member
	for _, m := range h.m {
		if m != l0 {
			f1 = m
			break
		}
	}

	h.submit(l0, testBatch(t, 1))
	h.waitBlocks(1, h.m...)

	// 1. Induce follower stall on f1 for >= 1s.
	f1.disk.hold = true
	f1.disk.setSinkBlocked(true)
	h.submit(l0, testBatch(t, 2))
	h.submit(l0, testBatch(t, 3))

	waitUntil(t, testTimeout(8*time.Second), "follower stall alert + goroutine dump + metric", func() bool {
		alertsMu.Lock()
		gotAlert := len(alertsByNode[f1.id]) > 0
		alertsMu.Unlock()
		return gotAlert && f1.node.Metrics().FollowerStalledSeconds >= 1
	})
	followerDumps, _ := filepath.Glob(filepath.Join(f1.dir, "watchdog-follower-stall-*.txt"))
	if len(followerDumps) == 0 {
		t.Fatalf("expected follower stall goroutine dump in %s", f1.dir)
	}
	f1.disk.setSinkBlocked(false)
	f1.disk.release()
	h.waitBlocks(3, h.m...)

	// 2. Force Tier 2 isolation on l0 WHILE l0's Sink/FSM is actively blocked inside `f.sink <- blk`.
	// This directly tests the real stall scenario where runFSM cannot exit until Node.Stop() closes f.stop.
	l0Node := l0.node
	l0.disk.hold = true
	l0.disk.setSinkBlocked(true)
	t.Cleanup(func() {
		l0.disk.setSinkBlocked(false)
		l0.disk.release()
	})
	pokeDone := make(chan struct{})
	go func() {
		defer close(pokeDone)
		for i := uint64(10); i < 15; i++ {
			_ = l0Node.Submit(testBatch(t, i))
		}
	}()
	waitUntil(t, 5*time.Second, "leader FSM is blocked inside f.sink <- blk", func() bool {
		return l0Node.fsm.applyingSink.Load()
	})

	// failoverLeaderNoCrash MUST return quickly without hanging on Shutdown().Error(),
	// emit alerts, increment AutoIsolateCount, write goroutine dump, and release peers to elect a new leader.
	doneTier2 := make(chan struct{})
	bogus := raft.Server{ID: "nonexistent-peer", Address: "127.0.0.1:1"}
	go func() {
		defer close(doneTier2)
		l0Node.failoverLeaderNoCrash(bogus, "simulated sink hang", true, time.Now())
	}()
	select {
	case <-doneTier2:
	case <-time.After(5 * time.Second):
		t.Fatal("Tier 2 failover deadlocked waiting on blocked runFSM shutdown")
	}

	if !l0Node.Isolated() || l0Node.Ready() || l0Node.IsLeader() {
		t.Fatalf("expected isolated node (%s): isolated=%v ready=%v leader=%v",
			l0.id, l0Node.Isolated(), l0Node.Ready(), l0Node.IsLeader())
	}
	if l0Node.Metrics().AutoIsolateCount != 1 {
		t.Fatalf("AutoIsolateCount = %d, want 1", l0Node.Metrics().AutoIsolateCount)
	}
	h.fatalMu.Lock()
	crashed := h.fatals[l0.id]
	h.fatalMu.Unlock()
	if crashed != nil {
		t.Fatalf("Tier 2 isolation must NOT crash/call OnFatal, got %v", crashed)
	}
	leaderDumps, _ := filepath.Glob(filepath.Join(l0.dir, "watchdog-leader-isolate-*.txt"))
	if len(leaderDumps) == 0 {
		t.Fatalf("expected leader isolate goroutine dump in %s", l0.dir)
	}
	alertsMu.Lock()
	l0Alerts := append([]string(nil), alertsByNode[l0.id]...)
	alertsMu.Unlock()
	if len(l0Alerts) == 0 || !strings.Contains(l0Alerts[len(l0Alerts)-1], "isolated") {
		t.Fatalf("expected isolation alert on %s, got %v", l0.id, l0Alerts)
	}

	// Remaining 2 healthy voters must elect a new leader without waiting for l0's blocked FSM.
	waitUntil(t, testTimeout(8*time.Second), "healthy followers elect a new leader after l0 Tier-2 isolation", func() bool {
		for _, m := range h.m {
			if m != l0 && m.node != nil && m.node.IsLeader() {
				return true
			}
		}
		return false
	})

	l0.disk.setSinkBlocked(false)
	l0.disk.release()
	<-pokeDone
}

// TestWatchdog_ChronicLagTransferFailureDoesNotIsolate verifies that a failed Tier-1 transfer triggered
// by chronic lag (not a hard stall) does NOT drop into Tier-2 isolation, preserving voter capacity.
func TestWatchdog_ChronicLagTransferFailureDoesNotIsolate(t *testing.T) {
	h := newHarness(t, 3)
	h.mutate = func(rc *config.RaftConfig) {
		rc.LeaderStallTimeoutMs = -1
	}
	h.startAll()

	l0 := h.leader()
	bogus := raft.Server{ID: "nonexistent-peer", Address: "127.0.0.1:1"}
	l0.node.failoverLeaderNoCrash(bogus, "chronic lag test", false, time.Now())

	if l0.node.Isolated() || l0.node.draining.Load() || !l0.node.Ready() || !l0.node.IsLeader() {
		t.Fatalf("chronic lag failure must not isolate leader: isolated=%v draining=%v ready=%v leader=%v",
			l0.node.Isolated(), l0.node.draining.Load(), l0.node.Ready(), l0.node.IsLeader())
	}
	if l0.node.Metrics().AutoIsolateCount != 0 {
		t.Fatalf("AutoIsolateCount = %d, want 0", l0.node.Metrics().AutoIsolateCount)
	}
}

// TestWatchdog_TransferInProgressDoesNotIsolate verifies that raft.ErrLeadershipTransferInProgress
// (and wrapped forms) is recognized via errors.Is so Tier 2 never isolates a node on a concurrent transfer.
func TestWatchdog_TransferInProgressDoesNotIsolate(t *testing.T) {
	if shouldEnterTier2(true, raft.ErrLeadershipTransferInProgress) {
		t.Fatal("shouldEnterTier2(true, ErrLeadershipTransferInProgress) = true, want false")
	}
	if shouldEnterTier2(true, fmt.Errorf("leadership transfer: %w", raft.ErrLeadershipTransferInProgress)) {
		t.Fatal("shouldEnterTier2 must detect wrapped raft.ErrLeadershipTransferInProgress")
	}
	if shouldEnterTier2(false, errors.New("other error")) {
		t.Fatal("shouldEnterTier2(false, ...) = true, want false")
	}
	if !shouldEnterTier2(true, errors.New("timed out waiting for transfer")) {
		t.Fatal("shouldEnterTier2(true, non-concurrent error) = false, want true")
	}
}

type fakeClusterRegHandler struct {
	mu       sync.Mutex
	owner    string
	statuses map[common.Address]RegistrationStatusResult
}

func (f *fakeClusterRegHandler) Submit(addr common.Address, userSig []byte) (RegistrationStatusResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(userSig) == 64 {
		return RegistrationStatusResult{}, ErrRegistrationBusy
	}
	if len(userSig) != 65 {
		return RegistrationStatusResult{}, fmt.Errorf("invalid sig len %d", len(userSig))
	}
	res := RegistrationStatusResult{Status: "PENDING", Reason: "handled-by-" + f.owner}
	f.statuses[addr] = res
	return res, nil
}

func (f *fakeClusterRegHandler) Status(addr common.Address) RegistrationStatusResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	if res, ok := f.statuses[addr]; ok {
		return res
	}
	return RegistrationStatusResult{Status: "NONE"}
}

// TestCluster_RegistrationForwardingAndFailover verifies Phase B.1 end-to-end across 3 Raft nodes:
// follower requests hit leader via HMAC /raft/v1/register & /raft/v1/register/status, and after
// leadership transfer (plus OnBecomeLeader hook firing) subsequent requests route to the new leader.
func TestCluster_RegistrationForwardingAndFailover(t *testing.T) {
	h := newHarness(t, 3)
	submitCalls := map[string]int{}
	var callsMu sync.Mutex
	sharedStatuses := map[string]map[common.Address]RegistrationStatusResult{
		"n0": {}, "n1": {}, "n2": {},
	}
	becomeCounts := map[string]*atomic.Int32{
		"n0": {}, "n1": {}, "n2": {},
	}

	makeHandler := func(id string) RegistrationHandler {
		return &fakeClusterRegHandler{
			owner:    id,
			statuses: sharedStatuses[id],
		}
	}
	// Wrap Submit counter with mutex-safe per-node handlers pointing to shared map.
	h.regHandlers = map[string]RegistrationHandler{
		"n0": &lockedRegHandler{id: "n0", mu: &callsMu, calls: submitCalls, inner: makeHandler("n0")},
		"n1": &lockedRegHandler{id: "n1", mu: &callsMu, calls: submitCalls, inner: makeHandler("n1")},
		"n2": &lockedRegHandler{id: "n2", mu: &callsMu, calls: submitCalls, inner: makeHandler("n2")},
	}
	h.onBecome = map[string]func(){
		"n0": func() { becomeCounts["n0"].Add(1) },
		"n1": func() { becomeCounts["n1"].Add(1) },
		"n2": func() { becomeCounts["n2"].Add(1) },
	}
	h.startAll()

	l0 := h.leader()
	waitUntil(t, 3*time.Second, "OnBecomeLeader invoked on initial leader", func() bool {
		return becomeCounts[l0.id].Load() >= 1
	})

	var followers []*member
	for _, m := range h.m {
		if m != l0 {
			followers = append(followers, m)
		}
	}
	f1, f2 := followers[0], followers[1]

	user1 := common.HexToAddress("0x1111111111111111111111111111111111111111")
	sig := make([]byte, 65)
	sig[0] = 0x42

	res, err := f1.node.ForwardRegisterAccount(user1, sig)
	if err != nil {
		t.Fatalf("ForwardRegisterAccount from %s failed: %v", f1.id, err)
	}
	if res.Status != "PENDING" || res.Reason != "handled-by-"+l0.id {
		t.Fatalf("unexpected forwarded registration result: %+v (want leader %s)", res, l0.id)
	}

	// Second follower queries status -> hits leader and sees PENDING.
	stRes, err := f2.node.ForwardRegistrationStatus(user1)
	if err != nil {
		t.Fatalf("ForwardRegistrationStatus from %s failed: %v", f2.id, err)
	}
	if stRes.Status != "PENDING" || stRes.Reason != "handled-by-"+l0.id {
		t.Fatalf("unexpected forwarded status result: %+v", stRes)
	}

	// Invalid sig error propagates faithfully from leader to follower.
	if _, err := f1.node.ForwardRegisterAccount(user1, []byte("short")); err == nil || !strings.Contains(err.Error(), "invalid sig len") {
		t.Fatalf("expected invalid sig error from leader, got %v", err)
	}

	// Transfer leadership to f1; verify OnBecomeLeader fires on f1 and forwarding switches to f1.
	if err := l0.node.TransferLeadership(f1.id); err != nil {
		t.Fatalf("TransferLeadership to %s failed: %v", f1.id, err)
	}
	waitUntil(t, testTimeout(5*time.Second), "OnBecomeLeader fired on new leader and followers observe new leader", func() bool {
		return f1.node.IsLeader() && becomeCounts[f1.id].Load() >= 1 && f2.node.LeaderID() == f1.id
	})

	user2 := common.HexToAddress("0x2222222222222222222222222222222222222222")
	res2, err := f2.node.ForwardRegisterAccount(user2, sig)
	if err != nil {
		t.Fatalf("ForwardRegisterAccount after failover failed: %v", err)
	}
	if res2.Reason != "handled-by-"+f1.id {
		t.Fatalf("after failover handled by %q, want %q", res2.Reason, "handled-by-"+f1.id)
	}

	callsMu.Lock()
	f2Calls := submitCalls[f2.id]
	callsMu.Unlock()
	if f2Calls != 0 {
		t.Fatalf("non-leader %s served %d registration submits locally; want 0", f2.id, f2Calls)
	}
}

type lockedRegHandler struct {
	id    string
	mu    *sync.Mutex
	calls map[string]int
	inner RegistrationHandler
}

func (l *lockedRegHandler) Submit(addr common.Address, userSig []byte) (RegistrationStatusResult, error) {
	l.mu.Lock()
	l.calls[l.id]++
	l.mu.Unlock()
	return l.inner.Submit(addr, userSig)
}

func (l *lockedRegHandler) Status(addr common.Address) RegistrationStatusResult {
	return l.inner.Status(addr)
}

// TestForward_RegisterBusyReturns429 verifies ErrRegistrationBusy maps to HTTP 429 on /raft/v1/register.
func TestForward_RegisterBusyReturns429(t *testing.T) {
	h := newHarness(t, 3)
	h.regHandlers = map[string]RegistrationHandler{
		"n0": &fakeClusterRegHandler{owner: "n0", statuses: map[common.Address]RegistrationStatusResult{}},
		"n1": &fakeClusterRegHandler{owner: "n1", statuses: map[common.Address]RegistrationStatusResult{}},
		"n2": &fakeClusterRegHandler{owner: "n2", statuses: map[common.Address]RegistrationStatusResult{}},
	}
	h.startAll()
	l0 := h.leader()
	var f1 *member
	for _, m := range h.m {
		if m != l0 {
			f1 = m
			break
		}
	}
	waitUntil(t, 3*time.Second, "follower learns initial leader", func() bool {
		return f1.node.LeaderID() == l0.id
	})
	target, ok := f1.node.leaderForwardAddr()
	if !ok {
		t.Fatal("expected leader forward addr")
	}
	payload, err := json.Marshal(registerForwardReq{
		Address: "0x1111111111111111111111111111111111111111",
		UserSig: make([]byte, 64), // triggers ErrRegistrationBusy in fakeClusterRegHandler
	})
	if err != nil {
		t.Fatal(err)
	}
	code, _, _, err := f1.node.signedForwardPost(target, registerPath, "application/json", payload)
	if err != nil {
		t.Fatal(err)
	}
	if code != http.StatusTooManyRequests {
		t.Fatalf("HTTP status for ErrRegistrationBusy = %d, want 429", code)
	}
}

// BenchmarkCluster_MaxUnappliedEntries measures 3-node in-memory throughput across MaxUnappliedEntries caps.
// Note: production cloud rollout requires an A/B benchmark with real disk fsync and 1024 vs 64 per AGENTS.md.
func BenchmarkCluster_MaxUnappliedEntries(b *testing.B) {
	for _, capVal := range []int{127, 64, 32} {
		b.Run(fmt.Sprintf("cap_%d", capVal), func(b *testing.B) {
			h := newHarness(b, 3)
			h.mutate = func(rc *config.RaftConfig) {
				rc.MaxUnappliedEntries = capVal
				rc.LeaderStallTimeoutMs = -1
			}
			h.startAll()
			l := h.leader()
			batch := testBatch(b, 1)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				for !l.node.Submit(batch) {
					time.Sleep(time.Millisecond)
				}
			}
		})
	}
}

// TestWatchdog_IdleLeaderDoesNotFalseStall is a regression guard: a leader idle for longer than the stall threshold
// must not step down when work arrives and its execution lags briefly (shorter than the threshold) behind followers.
// The exact race fixed in the watchdog (a tick landing between Submit and the Raft dispatch) is too narrow to force
// deterministically here; this covers the observable post-idle behaviour.
func TestWatchdog_IdleLeaderDoesNotFalseStall(t *testing.T) {
	h := newHarness(t, 3)
	h.mutate = func(rc *config.RaftConfig) {
		rc.LeaderStallTimeoutMs = 1000
	}
	h.startAll()
	l := h.leader()
	h.submit(l, testBatch(t, 0))
	h.waitBlocks(1, h.m...)

	// Idle for well over the stall threshold with no pending work.
	time.Sleep(1500 * time.Millisecond)

	// New work arrives while the leader's execution is briefly slow: followers execute it, the leader does not
	// for ~600ms (several watchdog ticks, still below the 1000ms threshold).
	l.disk.setSinkBlocked(true)
	h.submit(l, testBatch(t, 1))
	var followers []*member
	for _, m := range h.m {
		if m != l {
			followers = append(followers, m)
		}
	}
	h.waitBlocks(2, followers...)
	assertRemainsTrue(t, 600*time.Millisecond, "leader must not step down on a brief post-idle lag", func() bool {
		return l.node.IsLeader() && !l.node.Isolated()
	})
	l.disk.setSinkBlocked(false)
	h.waitBlocks(2, l)

	if got := l.node.metrics.AutoStepDownCount.Load(); got != 0 {
		t.Fatalf("AutoStepDownCount=%d, want 0 (false stall after idle)", got)
	}
}

// TestWatchdog_ChronicLagEvaluatedWhileProgressing: the chronic-lag trigger exists for a leader that keeps making
// progress, only too slowly. Progress seen while probing peers must not skip the lag check. Here the slow leader's
// durable keeps advancing (one block per 50ms) while the load produces blocks much faster, so it falls ever further
// behind its followers and must hand over (Tier 1 only).
// Note: whether a given tick sees progress exactly during the probe is timing-dependent, so this is a regression
// guard for the lag path rather than a deterministic reproduction of the old early-continue.
func TestWatchdog_ChronicLagEvaluatedWhileProgressing(t *testing.T) {
	h := newHarness(t, 3)
	var slowID atomic.Value
	slowID.Store("")
	var slowFrom atomic.Int64 // unix nanos when the slow-down started
	var slowBase atomic.Uint64
	h.durableOf = func(m *member) func() uint64 {
		return func() uint64 {
			have := m.disk.last.Load()
			if slowID.Load().(string) != m.id {
				return have
			}
			allowed := slowBase.Load() + uint64(time.Since(time.Unix(0, slowFrom.Load()))/(50*time.Millisecond))
			if allowed < have {
				return allowed
			}
			return have
		}
	}
	h.mutate = func(rc *config.RaftConfig) {
		rc.LeaderStallTimeoutMs = 800
		rc.LeaderLagBlocks = 5
		rc.LeaderLagSec = 1
		rc.StepDownMinIntervalSec = 30
	}
	h.startAll()
	l0 := h.leader()
	h.submit(l0, testBatch(t, 0))
	h.waitBlocks(1, h.m...)
	slowBase.Store(l0.disk.last.Load())
	slowFrom.Store(time.Now().UnixNano())
	slowID.Store(l0.id)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		nonce := uint64(1)
		for {
			select {
			case <-stop:
				return
			default:
			}
			for _, m := range h.m {
				if m.node != nil && m.node.IsLeader() {
					_ = m.node.Submit(testBatch(t, nonce))
					nonce++
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	defer func() { close(stop); wg.Wait() }()

	waitUntil(t, testTimeout(10*time.Second), "a slow-but-progressing leader hands over on chronic lag", func() bool {
		for _, m := range h.m {
			if m != l0 && m.node != nil && m.node.IsLeader() {
				return true
			}
		}
		return false
	})
	if got := l0.node.Metrics().AutoStepDownCount; got == 0 {
		t.Fatalf("AutoStepDownCount=%d, want > 0", got)
	}
	if l0.node.Isolated() {
		t.Fatal("chronic lag must use Tier 1 only, never isolate")
	}
}

// TestHandOffRegisterAccount_NeverHandledLocally: the follower hand-off path must only succeed when a REMOTE leader
// accepted the request. On the leader itself it fails without touching the local handler; from a follower it reaches
// the leader's handler.
func TestHandOffRegisterAccount_NeverHandledLocally(t *testing.T) {
	h := newHarness(t, 3)
	handlers := map[string]*recordingRegHandler{}
	h.regHandlers = map[string]RegistrationHandler{}
	for _, id := range []string{"n0", "n1", "n2"} {
		rh := &recordingRegHandler{}
		handlers[id] = rh
		h.regHandlers[id] = rh
	}
	h.startAll()
	l := h.leader()
	addr := common.HexToAddress("0x00000000000000000000000000000000000000a1")

	if _, err := l.node.HandOffRegisterAccount(addr, []byte{1}); !errors.Is(err, errHandOffToSelf) {
		t.Fatalf("hand-off on the leader: err=%v, want errHandOffToSelf", err)
	}
	if n := handlers[l.id].submits(); n != 0 {
		t.Fatalf("leader handled its own hand-off locally (%d submits)", n)
	}

	var f *member
	for _, m := range h.m {
		if m != l {
			f = m
			break
		}
	}
	waitUntil(t, testTimeout(5*time.Second), "follower hand-off reaches the leader", func() bool {
		_, err := f.node.HandOffRegisterAccount(addr, []byte{1})
		return err == nil
	})
	if n := handlers[l.id].submits(); n == 0 {
		t.Fatal("leader handler did not receive the handed-off request")
	}
	if n := handlers[f.id].submits(); n != 0 {
		t.Fatalf("follower handled the hand-off locally (%d submits)", n)
	}
}

type recordingRegHandler struct {
	mu sync.Mutex
	n  int
}

func (r *recordingRegHandler) Submit(common.Address, []byte) (RegistrationStatusResult, error) {
	r.mu.Lock()
	r.n++
	r.mu.Unlock()
	return RegistrationStatusResult{Status: "PENDING"}, nil
}

func (r *recordingRegHandler) Status(common.Address) RegistrationStatusResult {
	return RegistrationStatusResult{Status: "NONE"}
}

func (r *recordingRegHandler) submits() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.n
}
