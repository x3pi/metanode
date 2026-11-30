# Rollup & Raft Execution (`pkg/rollup`)

Package `pkg/rollup` triển khai state machine, checkpoint/conservation, cross-node/account registration relay và chế độ đồng thuận Raft (`pkg/rollup/raftfeed`) cho Execution node (`consensus_mode = "raft"`).

## 1. Tài liệu vận hành & hiện hành

| Tài liệu | Vai trò |
|---|---|
| `RAFT_CLUSTER_RUNBOOK.md` | **Runbook vận hành cụm Raft**: cấu hình `consensus_mode = "raft"`, stall watchdog, `/health` & `/readiness`, xử lý sự cố và failover không crash |
| `RAFT_LEADER_FAILOVER_AND_PARENT_TX_PLAN.md` | Thiết kế đã hoàn tất (2026-11-30) cho no-crash leader stall failover & tập trung TX Parent Chain về leader |
| `C0_VERIFICATION_REPORT.md` | Báo cáo kiểm chứng tính xác định thực thi (C0) |
| `NOMT_STORAGE_ATOMICITY_DESIGN.md` | Thiết kế nguyên tử lưu trữ NOMT |

## 2. Đặc tả thiết kế & tương lai (Sequencer / Fraud Proof)

- `SEQUENCER_STEP_BY_STEP_PLAN.md`, `SEQUENCER_SCHEMAS_AND_TEST_PLAN.md`, `SEQUENCER_DESIGN.md`, `SEQUENCER_DIAGRAMS_AND_OPEN_ISSUES.md`: thiết kế tổng thể sequencer & các giai đoạn.
- `SEQUENCER_ERC20_STANDARD_TX_PROOF.md`, `L1_FRAUD_PROOF_DESIGN.md`, `FRAUD_PROOF_FEASIBILITY_AND_SOLUTIONS.md`: đặc tả bằng chứng gian lận (giai đoạn F).
- Tài liệu lịch sử (chỉ tham khảo, không triển khai theo nếu mâu thuẫn với các file trên): `SEQUENCER_IMPLEMENTATION_PLAN.md`, `SEQUENCER_PARENT_ANCHORING.md`, `SEQUENCER_ERC20_DISPUTE.md`, `SEQUENCER_FRAUD_PROOF_DESIGN.md`, `SEQUENCER_ERC20_USER_HISTORY_PROOF.md`, `N1_DURABILITY_REPORT.md`.

## 3. Thành phần code chính

- `raftfeed/`: Cụm `hashicorp/raft`, FSM, forwarder HMAC (`/raft/v1/register`, `/raft/v1/register/status`), stall watchdog (Tier-1 leadership transfer + Tier-2 isolate không crash), metrics.
- `registration_relay.go`, `account_registry_handler.go`: Điều phối đăng ký tài khoản/cluster lên Parent Chain (follower không drain queue gửi lên Parent Chain; forward qua leader).
- `statemachine.go`, `store.go`, `conservation.go`, `worker_*.go`: State machine rollup, checkpoint, nhận/gửi/reclaim tài sản.

## 4. Quy tắc bắt buộc

- **Zero-Fork:** thà pending còn hơn fork; không dùng timeout để quyết định dispatch.
- **No-Crash on Stall:** chỉ `fatal.Exit` khi phát hiện fork / lệch hash / hỏng dữ liệu; khi node đứng/chậm chỉ failover hoặc isolate riêng Raft.
- Mọi queue/worker phải có giới hạn bộ đệm rõ ràng; không I/O chặn trong vòng lặp async.
- Hook vào đường chạy Rust mặc định chỉ kích hoạt khi `consensus_mode = "raft"`.
