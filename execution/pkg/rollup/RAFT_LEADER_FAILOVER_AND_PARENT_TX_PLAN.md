# Kế hoạch: Tự động Failover Raft Leader khi treo thực thi (Không Crash) & Tập trung giao dịch gửi lên Parent Chain về Leader

> **STATUS: COMPLETED (2026-11-30).** Toàn bộ Phase A (no-crash leader stall failover, bounded inflight, watchdog, Tier-2 isolate) và Phase B (registration forwarding, leader-only relay drain, nonce reset) đã triển khai và kiểm thử xong. Tài liệu vận hành xem tại [RAFT_CLUSTER_RUNBOOK.md](./RAFT_CLUSTER_RUNBOOK.md).

> Tài liệu này tổng hợp thiết kế và kế hoạch triển khai cho 2 hạng mục cốt lõi nhằm tăng độ sẵn sàng (HA) và giảm tranh chấp nonce trên Parent Chain đối với cụm Execution `consensus_mode = "raft"`.
>
> **Rev 3 (2026-11-30):** cập nhật theo nguyên tắc vận hành (**chỉ crash/exit khi phát hiện fork hoặc hỏng bất biến dữ liệu; tuyệt đối KHÔNG crash process khi node chỉ bị đứng/chậm thực thi**) và đối chiếu lại code thực tế (`block_processor_network.go`, `quorum_client.go`, `parentchain/state.go`).
>
> **Rev 4 (2026-11-30):** bổ sung sau review Rev 3 — cách hiện thực A.1 tối giản, trigger tùy chọn "leader chậm kinh niên" (block tụt so với peer), hỏi `peerStatus` song song có timeout ngắn, xử lý follower vẫn kẹt sau khi nhường leader, đơn giản hóa Nấc 2 (bỏ re-init raft trong process), kiểm tra worker coi "already submitted" là thành công. Mỗi mục **[Rev 4]** có phần **Lý do** để reviewer đánh giá.

---

## 1. Kết luận kiến trúc (Xác nhận)

1. **Khi Raft leader bị treo thực thi (process còn sống nhưng không xử lý giao dịch/block) → CÓ, tự động chuyển leader sang node khỏe, NHƯNG KHÔNG CRASH process leader cũ.**
   - Khi leader chết hẳn / bị systemd `MemoryMax` OOM-kill, heartbeat mất nên follower tự bầu leader mới trong vài trăm ms – vài giây (an toàn, không fork, không mất tx đã commit).
   - Nếu leader bị treo ở tầng thực thi (`fsm.Apply` kẹt ở `f.sink <- blk` do nghẽn pipeline/DB hoặc swap/GC nặng) nhưng process vẫn sống, goroutine `heartbeat` riêng của `hashicorp/raft` vẫn gửi heartbeat đều → follower tưởng leader vẫn khỏe và **không tự bầu lại**, khiến cả cụm đứng im theo 1 node yếu/treo.
   - **Quy tắc fail-closed của hệ thống:** `fatal.Exit` (crash process) **chỉ** dùng khi xảy ra **fork / lệch hash đa số / hỏng entry / lỗi ghi log store** (`OnFatal` đã gắn sẵn ở `block_processor_network.go:127-131`). Khi node chỉ bị **đứng/chậm**, watchdog chỉ chuyển quyền leader sang follower khỏe rồi lùi về làm follower (hoặc ngắt riêng Raft nếu kẹt cứng) — **không gọi `n.fatal` / `os.Exit(1)`**.
2. **Giao dịch gửi lên Parent Chain → PHẢI tập trung về một mối duy nhất là Raft Leader.**
   - Tất cả replica trong cụm Raft bắt buộc dùng chung một `private_key` / `sequencer_address` (theo `execution/pkg/rollup/RAFT_CLUSTER_RUNBOOK.md`), và Parent Chain kiểm tra `senderKey == clusterPubKey` cho hầu hết các method (`METHOD_TRANSFER_FLOAT`, `METHOD_MARK_CLAIMED`, `METHOD_RECLAIM_FLOAT`, `METHOD_REGISTER_ACCOUNTS_BATCH`, `METHOD_SUBMIT_STATE_ROOT`, `METHOD_SUBMIT_BLOCK_CHECKPOINTS` trong `execution/pkg/parentchain/tx.go`).
   - Guard `IsLeader()` **không phải fence token** (luôn có cửa sổ 2 node cùng nghĩ mình là leader khi lease chưa hết hoặc `leaderLoop` bị chậm), nên chỉ dùng để **giảm** đụng nonce; **tính an toàn** (không có hiệu ứng kép trên Parent Chain) phải được đảm bảo bằng tính **idempotent** của từng method ở B.0.

---

## 2. Hiện trạng trong code (Đã đối chiếu thực tế)

### 2.1. Failover & `OnFatal` của `raftfeed`
- **`OnFatal` đã gắn sẵn ở `block_processor_network.go`:** `raftfeed.StartCluster` được gọi tại `execution/cmd/simple_chain/processor/block_processor_network.go:117-132` và **đã gắn `OnFatal`** gọi `fatal.Exit(...)` (`execution/pkg/fatal/fatal.go:14-47` ghi `crash.log` rồi `os.Exit(1)`). Do đó, mọi lỗi bất biến (lệch hash trong `attest.go`, lỗi giải mã/số thứ tự trong `fsm.go`, lỗi ghi `failClosedLogStore`) **đã tự thoát process đúng thiết kế** — không cần thêm bước gắn `OnFatal`.
- **Chưa có watchdog tự chuyển leader khi treo thực thi:** `LeadershipTransferToServer` hiện chỉ được gọi thủ công qua admin API (`execution/pkg/rollup/raftfeed/admin.go:324`).
- **Điểm nghẽn khi FSM treo:**
  - `fsm.Apply` đẩy block vào channel giới hạn `f.sink <- blk` (`execution/pkg/rollup/raftfeed/fsm.go:117-122`).
  - `fsm.Snapshot()` cũng giữ `f.mu` và chờ `durable() >= delivered` (`fsm.go:146-158`), nên `AppliedIndex` có thể đứng yên hợp lệ trong lúc pipeline vẫn đang flush dữ liệu xuống đĩa.
  - Trong `github.com/hashicorp/raft@v1.7.1`, `processLogs` đẩy batch đã commit vào `r.fsmMutateCh` (buffer `128`, `api.go:544`) bằng lệnh blocking `case r.fsmMutateCh <- batch:` (`raft.go:1302`). Nếu có quá 128 batch ứ trong `fsmMutateCh`, `leaderLoop` bị chặn cứng theo — khi đó ngay cả `LeadershipTransferToServer` (gửi vào `r.leadershipTransferCh` chờ `leaderLoop` đọc, `raft.go:2199`) cũng không được xử lý.
  - Goroutine `heartbeat` chạy độc lập (`replication.go:383`) nên vẫn gửi heartbeat tới follower.
  - `resultLoop` (`node.go:601`) chờ `in.future.Error()`, vốn chỉ xong sau khi FSM apply xong → `submitLocal` hết `submitCommitTimeout = 5s` (`node.go:39, 463`) trả `statusUncommitted`, rồi đầy `proposeQ` trả `statusFull`.
- **Bẫy ở `admin.go`:** `Node.TransferLeadership()` (`admin.go:296-335`) gọi `n.drain()` (`admin.go:282-293`), mà `drain()` chờ `AppliedIndex() >= LastIndex()`. Khi FSM đang kẹt, `drain()` sẽ timeout và từ chối chuyển leader.

### 2.2. Các thành phần gửi giao dịch lên Parent Chain
| Thành phần | File | Đã guard `IsLeader()` chưa? | Ghi chú |
|---|---|---|---|
| `CheckpointWorker` | `execution/pkg/rollup/worker_checkpoint.go:197` | **Đã có** | Chỉ leader gửi `METHOD_SUBMIT_BLOCK_CHECKPOINTS` |
| `SendWorker` | `execution/pkg/rollup/worker_send.go:100` | **Đã có** | Chỉ leader gửi `METHOD_TRANSFER_FLOAT` |
| `ReceiveWorker` | `execution/pkg/rollup/worker_receive.go:109` | **Đã có** | Chỉ leader gửi `METHOD_MARK_CLAIMED` |
| `ReclaimWorker` | `execution/pkg/rollup/worker_reclaim.go:72` | **Đã có** | Chỉ leader gửi `METHOD_RECLAIM_FLOAT` |
| `RegistrationWorker` | `execution/pkg/rollup/worker_registration.go` | Không cần | Chỉ poll đọc từ Parent Chain và propose system tx vào chain con |
| **`RegistrationRelay` / `mtn_registerAccount`** | `execution/cmd/simple_chain/mtn_registration_api.go:171-191`, `execution/pkg/rollup/registration_relay.go:780-825, 1129` | **CHƯA CÓ** | Follower nhận `mtn_registerAccount` vẫn tự lưu vào `r.queue` và gọi `SendRegisterAccount` / `SendRegisterAccountsBatch` lên Parent Chain → **nguồn gây đụng nonce** |
| **Startup self-register** | `execution/cmd/simple_chain/app.go:405-430` | **CHƯA CÓ** | Mọi node khi khởi động đều gọi `SendRegisterAccount` và `SendRegisterCluster` kể cả đã đăng ký sẵn → có thể đụng nonce khi restart cả cụm |

- **Nonce pipeline của `QuorumClient` (`execution/pkg/parentchain/quorum_client.go:144-224`):** Dùng `lastSent + 1` trong cửa sổ `maxNonceWindow = 256` theo state cục bộ của process, và **đã có sẵn hàm `ResetNonce()`** (`L219-224`) để ép đọc lại nonce đã commit trên chain — chỉ thiếu chỗ gọi khi node chuyển sang leader.
- **Hàng đợi `RegistrationRelay`:** `entries`/`queue` chỉ lưu cục bộ (bộ nhớ + persist riêng từng node), không replicate qua Raft.

---

## 3. Kế hoạch triển khai chi tiết

### Giai đoạn A — Watchdog tự động Failover khi Leader treo thực thi (Không Crash)

**Mục tiêu:** Khi leader bị treo/chậm thực thi quá ngưỡng trong khi có follower khỏe hơn, tự chuyển quyền leader sang follower khỏe đó và để node cũ chạy tiếp ở vai trò follower (hoặc tự cô lập/reset Raft nội bộ nếu kẹt cứng) — **tuyệt đối không gọi `n.fatal` / `fatal.Exit` để tránh crash process**. Giữ nguyên **Zero-Fork Invariant** (chỉ quyết định *ai làm leader*, không quyết định dispatch hay bỏ qua block).

#### A.1. Chặn trước ở `proposeLoop` để `leaderLoop` không bị khóa cứng bởi `fsmMutateCh`
- Hiện tại `proposeQ` có size mặc định `1024` (`raftconfig.go:39`), trong khi `fsmMutateCh` của `hashicorp/raft` chỉ có buffer `128`. Nếu `proposeLoop` (`node.go:558-592`) vẫn liên tục gọi `n.raft.Apply(...)` khi `fsm.Apply` đang kẹt, 128 batch sẽ lấp đầy `fsmMutateCh` và khóa luôn `leaderLoop` (làm cả `LeadershipTransferToServer` cũng bị kẹt theo).
- **Giải pháp:** Giới hạn số proposal chưa apply xong (ví dụ chỉ cho `proposeLoop` gọi `n.raft.Apply` khi `CommitIndex - AppliedIndex < maxUnappliedEntries` hoặc `len(inflightApply) < 64`, thấp hơn rõ rệt mức `128` của `fsmMutateCh`).
  - Lợi ích 1: Tạo backpressure sớm ở `proposeQ` (thay vì làm nghẽn bên trong `leaderLoop`).
  - Lợi ích 2: `leaderLoop` luôn rảnh để đọc `r.leadershipTransferCh`, giúp **Nấc 1 `LeadershipTransferToServer` luôn thành công và node cũ lùi về làm Follower êm ái mà không bao giờ cần crash**.
- **[Rev 4] Cách hiện thực tối giản:** giảm sức chứa channel `n.inflight` (`node.go:177`, hiện bằng `ProposeQueueSize` = 1024) xuống `MaxUnappliedEntries` (mặc định đề xuất `64`, cấu hình được). `proposeLoop` đã gửi blocking vào `n.inflight` sau mỗi `n.raft.Apply`, còn `resultLoop` chỉ lấy phần tử ra sau khi `future.Error()` trả về — tức sau khi FSM của leader apply xong entry đó. Vì vậy `len(n.inflight)` xấp xỉ số proposal chưa apply, và `proposeLoop` tự dừng khi chạm giới hạn; không cần bộ đếm mới.
  - **Lý do:** tận dụng cơ chế backpressure sẵn có thay vì thêm biến đếm/điều kiện mới (KISS, ít chỗ sai). `fsmMutateCh` đếm theo **batch** (mỗi batch tối đa `MaxAppendEntries` = 64 entry), nên giới hạn tính theo **entry** < 128 là dư an toàn; tổng tối đa ≈ 64 trong channel + 1 đang chờ ở `resultLoop` + 1 đang apply.
  - **Rủi ro cần đo:** độ sâu pipeline giảm từ 1024 xuống 64 có thể giảm TPS khi độ trễ apply cao. **[CHƯA ĐO]** — bắt buộc benchmark A/B (TPS, p99 submit latency) trước khi bật mặc định trên cloud; nếu giảm đáng kể thì chọn giá trị lớn hơn nhưng vẫn < 128.

#### A.2. Tiêu chí phát hiện leader treo (`stallWatchdogLoop`)
- Chạy goroutine `stallWatchdogLoop()` trong `Node` (`execution/pkg/rollup/raftfeed/node.go`), kiểm tra định kỳ mỗi `1s`–`2s`.
- Chỉ kích hoạt khi `n.raft.State() == raft.Leader`, chưa `failed`/`draining`, và cụm có ít nhất 3 voter (`len(n.voters()) >= 3`).
- Phát hiện dấu hiệu **FSM / execution pipeline của chính leader bị treo** khi thỏa điều kiện kéo dài liên tục quá ngưỡng cấu hình (ví dụ `leader_stall_stepdown_sec = 10s`–`15s`):
  1. `(n.raft.CommitIndex() > n.raft.AppliedIndex() || len(n.inflight) > 0)` **và cả** `AppliedIndex` **lẫn** `durable()` **không tăng** trong suốt khoảng thời gian ngưỡng. (Kiểm tra cả `durable()` để loại trừ lúc `fsm.Snapshot()` đang chờ pipeline flush đĩa bình thường.)
- **Điều kiện bắt buộc dựa trên bằng chứng từ peer (chống step-down dây chuyền):**
  - Hỏi `peerStatus` (endpoint HMAC nội bộ sẵn có) tới các voter khác và chỉ chuyển leader khi:
    1. Tồn tại **ít nhất một voter khỏe** (`!ps.Failed`) có **`ps.AppliedIndex > myAppliedIndex` hoặc `ps.LastBlock > myLastBlock`** (chứng minh cùng log commit đó, follower kia đã thực thi vượt qua điểm kẹt của leader; *không* đòi hỏi follower phải tiếp tục tăng giữa 2 lần hỏi vì khi leader kẹt, follower chạy tới `CommitIndex` rồi sẽ đứng chờ leader cấp block mới).
    2. Sau khi node này nhường leader, số voter khỏe còn liên lạc được vẫn **`>= quorum`** của cấu hình hiện tại.
  - Giới hạn tần suất: mỗi node tự step-down tối đa **1 lần / N phút** (cấu hình, ví dụ 10 phút).
- **[Rev 4] Hỏi `peerStatus` song song, mỗi request timeout ngắn (~1s qua `context`):** `n.client` hiện có `Timeout: forwardTimeout` = 8s (`node.go:182-183`); hỏi tuần tự mà gặp peer đang kẹt sẽ mất 8s/peer.
  - **Lý do:** watchdog phải ra quyết định trong vài giây. `Status()` (`admin.go:113`) không lấy lock (đọc atomic + `durable()`), nên peer khỏe luôn trả lời nhanh; peer không trả lời trong ~1s được coi là **không khỏe** và không được chọn làm đích, cũng không được tính vào số voter khỏe khi kiểm tra quorum.
- **[Rev 4] Trigger tùy chọn thứ hai — "leader chậm kinh niên" (block tụt so với peer), mặc định TẮT:** tiêu chí ở trên chỉ bắt leader **đứng hẳn**. Bổ sung trigger khi leader **vẫn tiến** nhưng luôn tụt sau follower:
  - Điều kiện: `bestHealthyPeer.LastBlock - my durable() >= leader_lag_blocks` (ví dụ ≥ 50) **liên tục** trong ≥ `leader_lag_sec` (ví dụ ≥ 30s); đích chuyển phải là chính peer vượt ít nhất `leader_lag_blocks`; dùng chung giới hạn tần suất 1 lần / N phút và điều kiện quorum ở trên.
  - **Lý do:** mọi submit chỉ được ack sau khi FSM **của leader** apply xong (`resultLoop` chờ `future.Error()`), nên leader chậm làm chậm cả cụm dù không đứng hẳn. Cụm cloud không đồng nhất phần cứng (`pri_1a/b/c` ~3.9 GB RAM, `pri_1d/e` máy lớn — `inventory.cloud.yml`), nên khả năng leader rơi vào node yếu là có thật.
  - **Vì sao cần ngưỡng lớn + hysteresis:** tránh ping-pong leader giữa 2 node có tốc độ dao động; chuyển leader có chi phí (cửa sổ `statusNoLeader`, batch phải retry).
  - **Vì sao mặc định tắt:** chưa có số liệu leader có thực sự tụt sau follower trên cloud hay không **[CHƯA ĐO]**. Trước khi bật: thu `LastBlock` của các node qua `Status` theo thời gian dưới tải thật để chọn `leader_lag_blocks`/`leader_lag_sec`.
  - Không ảnh hưởng Zero-Fork: chỉ quyết định *ai làm leader*, mọi node vẫn apply cùng một log Raft theo cùng thứ tự.
- *An toàn khi idle / mất quorum:* Khi chain rảnh, `CommitIndex == AppliedIndex` và `len(n.inflight) == 0` nên watchdog không kích hoạt; khi mất quorum, `hashicorp/raft` tự step down theo `LeaderLeaseTimeout`.

#### A.3. Cơ chế chuyển leader 2 nấc — Không Crash (`No-Crash Failover`)
1. **Nấc 1 — Fast step-down sang follower khỏe nhất (không gọi `n.drain()`):**
   - Đặt `n.draining.Store(true)` để từ chối batch mới qua `submitLocal` (trả `statusNoLeader` để caller retry sang leader mới).
   - Chọn voter khỏe có `AppliedIndex` / `LastBlock` cao nhất từ kết quả `peerStatus` ở A.2, gọi thẳng `n.raft.LeadershipTransferToServer(target.ID, target.Address)` (**không** qua `n.drain()`).
   - Chờ future của transfer trong goroutine riêng tối đa `1s`–`2s`:
     - Nếu `n.raft.State() != raft.Leader`: thành công! Gỡ `n.draining.Store(false)`. Node cũ tiếp tục chạy bình thường như một **Follower** (RPC vẫn mở, pipeline tiếp tục tiêu thụ phần ứ khi hồi phục, **không crash**).
     - Đồng thời gửi thông báo cảnh báo Telegram (nếu có hook) cho operator biết leader vừa tự nhường quyền do chậm/treo thực thi.
   - **[Rev 4] Node cũ vẫn có thể kẹt ở vai trò follower:** follower không có giới hạn A.1; khi `fsmMutateCh` của nó đầy, `appendEntries` → `processLogs` bị chặn, follower ngừng ack log → cụm chạy với N−1 node (cụm 3 voter: không còn dự phòng). Nếu `sink` thông lại, node tự hồi phục (ưu điểm của No-Crash). Nếu là deadlock vĩnh viễn, node kẹt im lặng mãi.
     - Xử lý: metric `raft_follower_stalled_seconds` + cảnh báo **leo thang** nếu follower kẹt quá M phút (ví dụ 5 phút): kèm dump goroutine (`runtime/pprof` "goroutine" debug=2) ra file trong thư mục log để chẩn đoán. Quyết định restart do **operator** (đúng nguyên tắc chỉ tự crash khi fork).
     - **Lý do:** không crash nghĩa là trách nhiệm phát hiện chuyển sang giám sát; nếu không có cảnh báo, cụm có thể mất khả năng chịu lỗi mà không ai biết.
2. **Nấc 2 — Fallback khi transfer quá timeout (hiếm gặp nếu A.1 đã chặn `fsmMutateCh`):**
   - **Không** gọi `n.fatal(...)` / `fatal.Exit(...)` (vì đây không phải fork).
   - Giữ `n.draining.Store(true)`, ngắt `n.raft.Shutdown()` để giải phóng cụm cho các follower bầu leader mới ngay (không kéo cả cluster chết theo), ghi log `ERROR` + bắn cảnh báo Telegram để operator biết node này đã rời Raft do kẹt cứng cần kiểm tra.
   - **[Rev 4] Bỏ phương án "tự re-init `raft` trong process".** Thay bằng: dump goroutine ra file, đảm bảo `Ready()` = false và health check của node báo không khỏe (để gateway nginx/LB rút node khỏi pool), cảnh báo; muốn quay lại cụm thì **operator restart process**.
     - **Lý do:** tại thời điểm này goroutine FSM vẫn kẹt và giữ `f.mu`, các store của raft cũ (BoltDB log/stable, snapshot) vẫn mở; tạo instance raft mới trên cùng store trong khi instance cũ chưa giải phóng hết là rủi ro hỏng dữ liệu và phức tạp (YAGNI). Restart là đường đã được kiểm chứng an toàn (`TestCluster_FullRestartContinuesWithoutReexecution`). Với A.1, Nấc 2 được kỳ vọng rất hiếm.
   - Process vẫn sống (không crash), RPC truy vấn read-only hoặc status vẫn phản hồi.

#### A.4. File cần sửa & kiểm thử cho Giai đoạn A
- `execution/pkg/config/raft_config.go` & `execution/pkg/rollup/raftfeed/raftconfig.go`: Thêm cấu hình `LeaderStallTimeoutMs` (và `MaxUnappliedEntries`, đặt `0` để tắt nếu cần). **[Rev 4]** Thêm `LeaderLagBlocks`, `LeaderLagSec` (0 = tắt trigger chậm kinh niên), `StepDownMinIntervalSec`, `FollowerStallAlertSec`; validate `MaxUnappliedEntries < 128` trong `effectiveRaftConfig`.
- `execution/pkg/rollup/raftfeed/node.go`: Giới hạn in-flight apply ở `proposeLoop`, thêm `stallWatchdogLoop()`, hook `OnBecomeLeader`, metrics đếm số lần tự step-down.
- `execution/pkg/rollup/raftfeed/cluster_test.go`:
  - `TestCluster_HungLeaderTransfersToHealthyFollowerWithoutCrash`: Chặn `Sink` trên leader (`n0`), kiểm tra:
    1. Leader chuyển êm sang follower khỏe (`n1`/`n2`) qua `LeadershipTransferToServer`.
    2. `OnFatal` **KHÔNG** bị gọi (node `n0` không crash).
    3. Các batch tiếp theo gửi tới cụm vẫn commit và thực thi bình thường trên `n1`/`n2`; khi mở lại `Sink` trên `n0`, `n0` bắt kịp và không fork.
  - `TestCluster_UniformSlownessDoesNotCascade`: Chặn/làm chậm `Sink` trên **mọi** node như nhau → watchdog **không** step-down, cụm giữ nguyên leader và tiếp tục khi hết chậm.
  - `TestCluster_StallDuringSnapshotDoesNotStepDown`: `Apply` bị chặn bởi `Snapshot()` trong khi `durable()` vẫn tăng → không step-down.
  - `TestCluster_TransferTargetsHealthyPeer`: 1 follower `LastBlock` cao hơn + 1 follower cũng đang kẹt → leader mới phải là follower khỏe.
  - **[Rev 4]** `TestNode_InflightBoundKeepsLeaderLoopFree`: chặn `Sink` trên leader, submit liên tục → số entry chưa apply không vượt `MaxUnappliedEntries`, và `LeadershipTransferToServer` vẫn hoàn tất.
  - **[Rev 4]** `TestCluster_ChronicallySlowLeaderTransfersOnce` (khi bật trigger lag): leader chậm nhưng vẫn tiến, tụt ≥ `LeaderLagBlocks` trong ≥ `LeaderLagSec` → chuyển leader **đúng 1 lần** sang peer vượt trội.
  - **[Rev 4]** `TestCluster_AlternatingSlownessDoesNotPingPong`: 2 node chậm xen kẽ → số lần chuyển leader bị chặn bởi giới hạn tần suất.
  - **[Rev 4]** `TestWatchdog_UnresponsivePeerIsNotTarget`: peer không trả `Status` trong ~1s → không được chọn làm đích, không tính vào voter khỏe.
  - **[Rev 4]** Benchmark A/B `MaxUnappliedEntries` 1024 vs 64 (TPS, p99 latency) theo quy trình PREREGISTERED (AGENTS.md Part 2.6) trước khi bật trên cloud.

---

### Giai đoạn B — Tập trung toàn bộ giao dịch gửi lên Parent Chain về Raft Leader

**Mục tiêu:** Mọi giao dịch dùng khóa cluster gửi lên Parent Chain chỉ xuất phát từ **Raft leader** qua một `QuorumClient` duy nhất để giảm tranh chấp nonce trên `0x5a075aC7...`; an toàn trong cửa sổ chuyển leader được đảm bảo bởi tính idempotent của Parent Chain.

#### B.0. Trạng thái idempotency trên Parent Chain (Đã xác minh trong code, cần khóa bằng unit test)
| Method | Cơ chế chống lặp trong `execution/pkg/parentchain/` | Trạng thái |
|---|---|---|
| `METHOD_TRANSFER_FLOAT` | `SourceSeq` (replicate qua Raft); `SendWorker` kiểm tra `GetTransferRecord` (`worker_send.go:208-216`) | Đã có — thêm test gửi 2 lần |
| `METHOD_MARK_CLAIMED` | `MarkClaimed` (`state.go:398-404`) kiểm tra `cur != FloatOutcomeNone` → trả `ErrFloatAlreadyResolved` | Đã có — thêm test gửi 2 lần |
| `METHOD_RECLAIM_FLOAT` | `ReclaimFloat` (`state.go:425-431`) kiểm tra `cur != FloatOutcomeNone` → trả `ErrFloatAlreadyResolved` | Đã có — thêm test gửi 2 lần |
| `METHOD_REGISTER_ACCOUNTS_BATCH` | Từng entry chạy snapshot riêng, lỗi (đã đăng ký) bị drop và bỏ qua (`tx.go:756-774`) | Đã có — thêm test gửi 2 lần |
| `METHOD_SUBMIT_STATE_ROOT` | `SubmitStateRoot` (`state.go:687-695`) kiểm tra `store.GetStateRoot(clusterHash, epoch)` nếu đã có thì reject | Đã có — thêm test gửi 2 lần |
| `METHOD_SUBMIT_BLOCK_CHECKPOINTS` | `SubmitBlockCheckpoints` (`state.go:757-770`) kiểm tra `cp.BlockNumber <= latestBlock`: khớp thì `continue` bỏ qua, lệch trả `ErrCheckpointConflict` | Đã có — thêm test gửi 2 lần |

- **[Rev 4] Phía worker phải coi "đã xử lý" là thành công, không retry mãi:** một số method idempotent bằng cách **trả lỗi** khi gửi lặp (`SubmitStateRoot`: "state root for epoch %d already submitted"; `MarkClaimed`/`ReclaimFloat`: `ErrFloatAlreadyResolved`). Cần rà soát worker/caller tương ứng xử lý các lỗi này như "đã hoàn tất" (giống `SendWorker` xác minh bằng `GetTransferRecord` khi gặp "wrong nonce"/"already resolved").
  - **Lý do:** idempotent ở Parent Chain chỉ đảm bảo không có hiệu ứng kép; nếu worker hiểu lỗi trùng là thất bại, nó sẽ retry vô hạn sau mỗi lần đổi leader (tốn nonce/gas, nhiễu log, có thể chặn hàng đợi theo thứ tự). Bổ sung test: "gửi lặp → worker chuyển trạng thái hoàn tất".

#### B.1. Forward `mtn_registerAccount` (và `mtn_getRegistrationStatus`) từ Follower về Leader
1. **Thêm endpoint nội bộ trên kênh HMAC của `raftfeed`** (`execution/pkg/rollup/raftfeed/forward.go` & `node.go`):
   - Tái sử dụng đúng cơ chế xác thực `forwardMAC(secret, nodeID, ts, path, body)`.
   - Thêm 2 đường dẫn nội bộ:
     - `POST /raft/v1/register`: Nhận `{user, user_sig}`, gọi `regRelay.Submit(...)` trên leader và trả JSON `RegistrationResult`.
     - `GET /raft/v1/register/status?user=0x...`: Cho phép follower hỏi trạng thái `PENDING` / `FAILED` đang nằm trong bộ nhớ của leader khi tra cứu cục bộ trả `NONE`.
   - Xử lý `307 Temporary Redirect` / `statusNoLeader` tương tự `forwardSingleBatch` (retry ngắn 1–2 lần nếu vừa đổi leader).
2. **Cập nhật RPC API ở `execution/cmd/simple_chain/mtn_registration_api.go`:**
   - Trong `RegisterAccount` (`L171-191`): Nếu `raftfeed.Enabled()` và `!raftfeed.IsLeader()`, forward sang leader qua `raftfeed` thay vì đẩy vào queue gửi Parent Chain của follower.
   - Trong `GetRegistrationStatus` (`L194-200`): Kiểm tra state on-chain cục bộ trước; nếu trả `RegStatusNone` và là follower, hỏi tiếp leader qua `/raft/v1/register/status`.

#### B.2. Guard `IsLeader()` bên trong `RegistrationRelay` (`execution/pkg/rollup/registration_relay.go`)
- Thêm `SetLeaderChecker(fn func() bool)` (mặc định `nil` → coi như `true` cho node đơn / test).
- Trong `RegistrationRelay.ProcessBatch()` (`L780-825`):
  - **Luôn giữ `r.drainWatch()` chạy trên mọi validator** (kể cả follower) để việc đối chiếu `watchOnly` / `lockProposer` khi tài khoản thuộc cluster khác vẫn đạt quorum.
  - Khi `r.isLeader != nil && !r.isLeader()`: **không** rút `r.queue` và **không** gọi `r.sendRegistrations(toSend)` lên Parent Chain; vẫn dọn entry nếu state on-chain đã `registered`/`locked`.

#### B.2b. Reset nonce pipeline khi node trở thành Leader
- Dùng trực tiếp hàm **`parentClient.ResetNonce()`** đã có sẵn tại `execution/pkg/parentchain/quorum_client.go:219-224` (`q.haveSent = false; q.inFlight = nil` dưới `nonceMu`).
- Gắn vào hook `OnBecomeLeader` của `raftfeed` (theo dõi chuyển trạng thái lên `raft.Leader`), để tránh nonce gap (`lastSent + 1`) khi node từng làm leader rồi mất quyền và sau đó lên lại.

#### B.2c. Request đăng ký đang chờ trên leader cũ khi failover
- Hàng đợi `RegistrationRelay` không replicate qua Raft nên nếu leader cũ mất quyền lúc đang giữ entry `PENDING`, client hỏi trên node khác có thể thấy `NONE`.
- **Giai đoạn này:** Giữ cơ chế idempotent + ghi rõ trong API/tài liệu client thấy `NONE`/`FAILED` (hoặc `PENDING` quá lâu) gửi lại `mtn_registerAccount`, leader mới xử lý bình thường. (Tùy chọn pha sau: đưa vào system tx qua Raft nếu cần 0% retry từ client.)

#### B.3. Chống đụng nonce lúc khởi động (`execution/cmd/simple_chain/app.go:405-430`)
- Trước khi gọi `SendRegisterAccount` (`L409`) và `SendRegisterCluster` (`L427`): kiểm tra trước trên Parent Chain (`GetAccountRegistry` / trạng thái cluster); nếu đã đăng ký rồi thì **bỏ qua không gửi tx**.
- Ở chế độ Raft, nếu chưa đăng ký thì **không** bắn từ mọi node ngay lúc khởi động (lúc chưa bầu xong leader), mà đưa vào tác vụ chạy một lần qua hook `OnBecomeLeader` cùng với B.2b.

#### B.4. File cần sửa & kiểm thử cho Giai đoạn B
- `execution/pkg/rollup/raftfeed/forward.go`, `node.go`, `raftfeed.go`: Endpoint HMAC `/raft/v1/register`, `/raft/v1/register/status` và hook `OnBecomeLeader`.
- `execution/pkg/rollup/registration_relay.go`: `SetLeaderChecker` và guard gửi Parent Chain trong `ProcessBatch()`.
- `execution/cmd/simple_chain/mtn_registration_api.go` & `app.go`: Forward từ follower về leader, wire `SetLeaderChecker`, gọi `parentClient.ResetNonce()` khi `OnBecomeLeader`, kiểm tra trước khi self-register lúc startup.
- Tests:
  - `execution/pkg/parentchain/tx_test.go` / `state_test.go`: Test idempotent ("gửi 2 lần → hiệu ứng 1 lần") cho cả 6 method trong bảng B.0.
  - `execution/pkg/parentchain/quorum_client_test.go`: Test `ResetNonce()` xóa pipeline `lastSent` để lấy lại nonce committed.
  - `execution/pkg/rollup/registration_relay_test.go`: Test `SetLeaderChecker(false)` không rút queue / không gửi tx Parent Chain, chuyển `true` thì gửi ngay; `watchOnly` vẫn chạy trên follower.
  - `execution/pkg/rollup/raftfeed/cluster_test.go`: Test forward `/raft/v1/register` từ follower sang leader và qua failover.

---

## 4. Thứ tự thực hiện & Triển khai an toàn

1. **Bước 1 (Giai đoạn B — giảm tranh chấp nonce Parent Chain):**
   - Khóa test idempotency (B.0) + `ResetNonce()` trên `OnBecomeLeader` (B.2b) + check startup (B.3).
   - Implement `SetLeaderChecker` cho `RegistrationRelay` (B.2) + forward `/raft/v1/register` (B.1).
   - Chạy `go test ./pkg/parentchain/... ./pkg/rollup/... ./cmd/simple_chain/...` và `go vet ./...`.
2. **Bước 2 (Giai đoạn A — Watchdog No-Crash Failover cho `raftfeed`):**
   - Implement giới hạn in-flight apply ở `proposeLoop` + `stallWatchdogLoop` (không gọi `n.fatal` / `fatal.Exit` khi treo thực thi) + toàn bộ test ở A.4 với `go test -race ./pkg/rollup/raftfeed/...`.
   - **[Rev 4]** Benchmark A/B `MaxUnappliedEntries` trước khi bật; trigger "leader chậm kinh niên" để mặc định tắt, chỉ bật sau khi có số liệu `LastBlock` giữa các node trên cloud; cấu hình cảnh báo follower kẹt + dump goroutine.
3. **Bước 3 (Rollout trên `inventory.cloud.yml` bằng rolling deploy):**
   - Build binary mới và dùng `--rolling` để nâng cấp từng node một (nâng follower trước, nâng leader cuối cùng) nhằm đảm bảo zero downtime cho hệ thống đang chạy thật.

---

## 5. [Rev 4] Câu hỏi mở đề nghị reviewer tập trung

1. **A.1:** giới hạn `n.inflight` ≈ 64 có thật sự đảm bảo `fsmMutateCh` (buffer 128, đếm theo batch) không bao giờ đầy trong mọi kịch bản không? Có nguồn entry nào khác đi vào FSM ngoài `proposeLoop` (no-op khi bầu leader, thay đổi cấu hình, barrier) đủ để phá giới hạn này không?
2. **A.2:** điều kiện "peer có `AppliedIndex`/`LastBlock` vượt mình" + "mình đứng yên ≥ ngưỡng" có trường hợp nào báo nhầm (ví dụ ngay sau khi restore snapshot, hoặc khi replica mới join còn đang bắt kịp) không?
3. **Trigger lag:** ngưỡng nên tính theo số block hay theo thời gian (block có kích thước thay đổi)? Có nên dùng tỷ lệ tốc độ apply thay vì độ lệch tuyệt đối?
4. **Nấc 1 → follower kẹt:** follower không có giới hạn A.1 có thể làm chậm leader mới không (leader mới chờ ack)? Với cụm 3 voter, sau khi 1 node kẹt, cụm còn đúng quorum — có cần hạ cấp node kẹt thành non-voter tự động không, hay để operator quyết?
5. **Zero-Fork:** xác nhận không có nhánh nào trong A dùng timeout để quyết định dispatch/bỏ qua block (chỉ quyết định leadership).
