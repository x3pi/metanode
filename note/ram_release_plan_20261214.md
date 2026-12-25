# Kế hoạch giải phóng RAM bị allocator giữ lại (pri_cloud, 2026-12-14)

> Trạng thái: **KẾ HOẠCH v2 — chưa sửa code, chưa deploy, không restart server.**
> v2 (sau phản biện): đổi `PagePool::alloc` sang LIFO, dọn phần trang lạnh ở đầu freelist,
> thêm `leaf_cache.evict()`, log chi tiết NOMT, tách công tắc, trigger theo `blockNumber`,
> tuỳ chọn giảm TLS (chỉ bật sau A/B), sửa trích dẫn.
> Bằng chứng raw: `note/evidence/ram_release_20261214/` (`heapwalk.txt`, `regions.txt`,
> `process_status.txt`, script đo chỉ-đọc trong `scripts/`).

---

## 1. Hiện trạng (số liệu đo)

Đo lúc 2026-12-14 10:12–10:40 UTC, process `simple_chain` chạy từ 2026-12-02 (chưa restart).

| Thành phần | pri_1a | pri_1b | Nguồn |
|---|---|---|---|
| RSS process | 2245 MB (10:12) → **2348 MB** (10:40), đỉnh VmHWM 2552 MB | 1418 MB | [ĐO] `process_status.txt` |
| Page pool NOMT (region 256 MB, Rust) | ~1130 MB (6 region) | ~656 MB (3 region) | [ĐO] `regions.txt` |
| glibc malloc **đang dùng** (≈ `cppAlloc`) | 246 MB | 196 MB | [ĐO] `heapwalk.txt` |
| glibc malloc **đã free nhưng giữ** (trim được) | **504 MB** | 45 MB | [ĐO] `heapwalk.txt` |
| Go runtime (Sys − HeapReleased) | ~578 MB | ~404 MB | [TÍNH] từ pprof trong `process_status.txt` |
| OS thread Go | 73 (sinh thêm 12-03, 12-07, 12-08) | 20 | [ĐO] `process_status.txt` |
| Dữ liệu NOMT trên đĩa (3 DB) | ~150 MB (`smart_contract_storage/ln` 117 MB) | ~150 MB | [ĐO] `du` trong phiên debug |
| Tải eth_call | 234–799 call/phút, liên tục | 2–7 call/phút | [ĐO] `HTTP-RPC-STATS` |
| Giới hạn eth_call song song | 4 (nproc=2 → `2*NumCPU` clamp [4,64]) | 4 | [ĐỌC CODE] `execution/pkg/mvm/mvm_api.go:83-90` |
| `MemoryMax` systemd | 3200M | 3200M | [ĐỌC CODE] `inventory.cloud.yml` |

**Kết luận:** dữ liệu thật của 1a ≈ 1b. Phần chênh (~900 MB) là **bộ nhớ đã free nhưng allocator không trả OS**:

1. **NOMT `PagePool`** — [ĐỌC CODE] `consensus/vendor/nomt/nomt/src/io/page_pool.rs` (263 dòng):
   - `grow()` `mmap` region 256 MB (`REGION_BYTE_SIZE`, L20), **không bao giờ** `madvise`/`munmap` tới khi drop (comment L129, `Drop for Inner` L248-260).
   - **Freelist chung là FIFO**: `alloc()` lấy từ **đầu** (`drain(..TLS_FREELIST_CAPACITY)`, L185), `dealloc()`/`grow()` đẩy vào **cuối** (L200). Hệ quả: pool xoay vòng qua **mọi** trang đã cấp → toàn bộ region dần nằm trong RAM dù working set nhỏ. [ĐO] khớp: pri_1b tải rất thấp nhưng 3 region resident 204–235 MB/256 MB (`regions.txt`). `drain(..1024)` còn là O(N) (memmove phần còn lại).
   - Mỗi thread giữ freelist TLS tới `2*TLS_FREELIST_CAPACITY-1 = 2047` trang (~8 MB) **mỗi pool** (L23, L189-201); 3 pool (`account_state`, `smart_contract_storage`, `stake_db`). [TÍNH] cận trên 73 thread × 3 pool × 8 MB ≈ 1.7 GB — **không phải số đo**, tỷ lệ thật [CHƯA ĐO].
   - `LeafCache::insert` không evict; `evict()` chỉ gọi khi commit ghi (`beatree/leaf_cache.rs`, `beatree/ops/update/mod.rs:106`) → giữa các lần ghi, cache vượt `nomt_leaf_cache_mb`. [TÍNH] bị chặn bởi dữ liệu leaf trên đĩa → phần vượt tối đa ~50 MB (117 − 64), nguồn phụ.
2. **glibc** — giữ ~504 MB đã free; code chỉ gọi `malloc_trim` ở luồng xapian (`execution/pkg/mvm/linker/src/xapian/xapian_manager.cpp:2370`).
3. **Go** — scavenger trả dần, nên RSS "giảm một xí rồi tăng lại".

[GIẢ THUYẾT] Mỗi burst tải cao hơn đỉnh cũ → Go sinh thêm OS thread (không huỷ) + allocator lên đỉnh mới → RAM tăng theo nấc. Thread tăng 18 → 73 không chỉ do eth_call (đã giới hạn 4).
Cache dữ liệu eth_call **không** phải nguyên nhân: giới hạn 4 MB và flush theo block ([ĐỌC CODE] `execution/cmd/simple_chain/eth_call_cache.go:20,161-168`).

---

## 2. Mục tiêu / Không làm

**Mục tiêu:** trả cho OS phần RAM allocator giữ dư **trong lúc node vẫn chịu tải liên tục**, không giảm throughput, không thêm lock vào đường nóng.

**Không làm:**
- Giảm số eth_call song song → đã là 4, giảm thêm làm chậm user.
- Thu hồi trang trong freelist TLS của thread khác → race, có thể ghi đè trang đang dùng → hỏng state → **nguy cơ fork**. Cấm.
- Chờ `active == 0` → tải liên tục nên không bao giờ xảy ra.
- Timer/ticker → kích hoạt theo **block** (data-driven), thống nhất Zero-Fork rule.
- Sửa `LeafCache::insert` để evict trên đường đọc → upstream cố ý không evict ở đây; thay bằng gọi `evict()` trong lần dọn định kỳ.

**Tuỳ chọn (không bật mặc định):** giảm `TLS_FREELIST_CAPACITY` — xem 3.5.

---

## 3. Thiết kế

### 3.1 Kích hoạt (theo `blockNumber`)

- `ChainState.SetcurrentBlockHeader()` (`execution/pkg/blockchain/chain_state.go:646`) gửi **non-blocking** `blockNumber` vào channel buffer 1 (`select { case ch <- bn: default: }`), không chặn commit path.
- Hàm này được gọi ở 4 nơi, kể cả startup/recovery/rollback (`execution/cmd/simple_chain/app_blockchain.go:1780`, `processor/block_processor_state.go:136`, `processor/block_processor_core.go:903`, `pkg/blockchain/block_state_commit.go:322`) → **không đếm số lần gọi**:
  - `bn >= lastTriggered + N` → chạy dọn, `lastTriggered = bn`;
  - `bn < lastTriggered` (rollback) → `lastTriggered = bn` (không kẹt sau rollback);
  - còn lại → bỏ qua.
- Một goroutine `memReleaser` duy nhất; `atomic.Bool running`: lần trước chưa xong → bỏ qua.
- Env (cùng pattern `META_MAX_CONCURRENT_ETH_CALL`), tắt từng phần không cần build lại:
  - `META_MEM_RELEASE_EVERY_BLOCKS` — `N`; `0` = tắt toàn bộ. Mặc định đề xuất `50` ([CHƯA ĐO] block rate, chốt sau khi xem log).
  - `META_MEM_RELEASE_NOMT` — `0` tắt bước NOMT (mặc định bật).
  - `META_MEM_RELEASE_MALLOC_TRIM` — `0` tắt bước `malloc_trim` (mặc định bật).

### 3.2 NOMT `PagePool` — đổi sang LIFO (bắt buộc, làm trước)

`alloc()` lấy batch từ **cuối** freelist (trang vừa `dealloc`, còn nóng):

```rust
let start = freelist.len() - TLS_FREELIST_CAPACITY;
tls_freelist.extend(freelist.drain(start..));
```

- O(1) thay vì O(N); giữ nguyên số lần lấy lock.
- Không ảnh hưởng tính đúng: các trang tương đương nhau, địa chỉ trang không tham gia hash/state.
- Sau khi đổi, trang lạnh (ít dùng) dồn về **đầu** freelist và nằm yên.

### 3.3 NOMT — `release_free_pages(keep_pages)` dọn phần lạnh

`PagePool::release_free_pages(&self, keep_pages: usize) -> usize` (bytes đã trả):

1. **Trong** `freelist.write()`: nếu `len > keep_pages` → `let hot = freelist.split_off(len - keep_pages); let cold = mem::replace(&mut *freelist, hot);` — chỉ copy `keep_pages` phần tử (O(keep)), không sort/syscall trong lock.
2. **Ngoài lock**: sort `cold`, gộp dải liên tục, `libc::madvise(ptr, len, MADV_DONTNEED)` từng dải.
3. **Trong lock**: đặt `cold` về **đầu** freelist (`cold.extend_from_slice(&freelist); *freelist = cold;`) để LIFO không lấy lại chúng trước trang nóng. O(len) memcpy con trỏ (~vài trăm KB), chỉ lúc dọn.

- `keep_pages` mặc định 8192 (32 MB/pool): thread đang chạy lấy trang nóng ở cuối, không phải `grow()` region mới.
- An toàn: trang trong freelist chung không có `FatPage`/I/O trỏ tới; giữ clone `PagePool` suốt hàm để `Inner` không bị drop. Trang zero sau `MADV_DONTNEED` không phá logic — **xác nhận khi code**: grep 13 call site `alloc()`/`alloc_fat_page()` để chắc mọi trang mới đều được ghi đè trước khi đọc.
- Getter thống kê: `PagePool::stats() -> (n_regions, global_free_pages)` để log.

### 3.4 NOMT — `Nomt::release_memory(keep_pages)`

Trong `consensus/vendor/nomt/nomt/src/lib.rs`, theo thứ tự:
1. `leaf_cache.evict()` — đưa LeafCache về `nomt_leaf_cache_mb`; các `FatPage` bị drop quay về freelist (của thread gọi). Không đổi đường đọc.
2. `page_pool.release_free_pages(keep_pages)`.
3. Trả về `{released_bytes, regions_bytes, global_free_bytes}`.

Expose:
- FFI `nomt_release_memory(handle, keep_pages, *out_stats)` trong `execution/pkg/nomt_ffi/rust_lib/src/lib.rs` + `nomt_ffi.h`.
- Go `(*Handle).ReleaseMemory(keepPages int) (ReleaseStats, bool)` trong `execution/pkg/nomt_ffi/bridge.go`: `h.mu.RLock()` + **`if h == nil || h.ptr == nil { return ..., false }`** (`Close()` đặt `h.ptr = nil` dưới `h.mu.Lock()`, `bridge.go:184-188`).
- `trie.ReleaseAllNomtMemory(keepPages int)` trong `execution/pkg/trie/trie_factory.go`: copy danh sách handle dưới `globalNomtHandlesMu`, gọi ngoài lock.

### 3.5 Tuỳ chọn: giảm `TLS_FREELIST_CAPACITY` (chỉ bật sau A/B)

- Giảm 1024 → 128: TLS giữ tối đa 255 trang (~1 MB)/thread/pool. [TÍNH] cận trên 73 × 3 × 1 MB ≈ 220 MB thay vì ~1.7 GB.
- Chi phí: lấy `freelist.write()` mỗi 128 alloc/dealloc thay vì 1024. Trên đường đọc mỗi alloc đi kèm 1 lần đọc đĩa; trên commit path nhiều alloc hơn. [CHƯA ĐO] tranh lock trên máy 2 vCPU.
- Quy trình: chỉ làm khi log `[MEM-RELEASE]` cho thấy phần lớn RAM pool **không** nằm ở global freelist (tức kẹt ở TLS). Bắt buộc A/B theo AGENTS.md Part 2.6.3 (ghi commit + `sha256sum` 2 binary vào `PREREGISTERED.md`), so latency eth_call + thời gian commit block.

### 3.6 glibc — `malloc_trim(0)`

- `mvm.MallocTrim() int` (cgo `#include <malloc.h>`) trong `execution/pkg/mvm`.
- Chạy **sau** bước NOMT, cùng goroutine `memReleaser`.
- Rủi ro: lock lần lượt 2 arena → thread malloc trên arena đó chờ. [CHƯA ĐO] → log `trimDur`, tắt riêng bằng `META_MEM_RELEASE_MALLOC_TRIM=0`.

### 3.7 Log đo

Mỗi lần dọn 1 dòng:
```
[MEM-RELEASE] block=<n> nomtDur=<d> nomtReleasedMB=<x> nomtRegionsMB=<r> nomtGlobalFreeMB=<g> trimDur=<d> rssBeforeMB=<a> rssAfterMB=<b> cppFreeBeforeMB=<c> cppFreeAfterMB=<e> threads=<t>
```
(`nomt*` cộng dồn 3 handle; RSS từ `readProcMemBreakdown()`, cppFree từ `mvm.GetNativeMemoryStats()` — đã có trong `execution/cmd/simple_chain/app.go`.)

`nomtRegionsMB − nomtGlobalFreeMB − leaf/page cache` ≈ phần trang đang dùng + kẹt ở TLS → căn cứ quyết định 3.5.

---

## 4. Các bước thực hiện

| # | Việc | File |
|---|---|---|
| 1 | `alloc()` LIFO + unit test | `consensus/vendor/nomt/nomt/src/io/page_pool.rs` |
| 2 | `release_free_pages` + `stats()` + unit test | `consensus/vendor/nomt/nomt/src/io/page_pool.rs` |
| 3 | `Nomt::release_memory` (evict leaf cache + release pool) | `consensus/vendor/nomt/nomt/src/lib.rs` (+ accessor leaf cache qua store/beatree nếu cần) |
| 4 | FFI `nomt_release_memory` + header | `execution/pkg/nomt_ffi/rust_lib/src/lib.rs`, `execution/pkg/nomt_ffi/nomt_ffi.h` |
| 5 | Go bridge `ReleaseMemory` (nil-check) + test | `execution/pkg/nomt_ffi/bridge.go`, `bridge_test.go` |
| 6 | `ReleaseAllNomtMemory` | `execution/pkg/trie/trie_factory.go` |
| 7 | `MallocTrim` | `execution/pkg/mvm/` (file cgo nhỏ mới) |
| 8 | Tín hiệu `blockNumber` non-blocking + `memReleaser` + 3 env + log | `execution/pkg/blockchain/chain_state.go`, `execution/cmd/simple_chain/mem_release.go` (mới) |
| 9 | Cập nhật `PROJECT_STRUCTURE.md` (đổi FFI Go↔Rust) | `PROJECT_STRUCTURE.md` |
| 10 | `build_check.sh` sạch lỗi + warning; `go test` package bị ảnh hưởng | `consensus/metanode/scripts/build_check.sh` |
| — | (Tuỳ chọn, sau A/B) giảm `TLS_FREELIST_CAPACITY` | `page_pool.rs` |

### Test bắt buộc

- **Rust LIFO**: dealloc trang A rồi alloc → nhận lại đúng các trang vừa trả (khi TLS rỗng/đầy theo kịch bản); freelist không mất/trùng trang.
- **Rust `release_free_pages`**: alloc M trang, ghi pattern, dealloc hết → release(keep):
  - trả về đúng `(len − keep) × PAGE_SIZE`; tổng số trang trong freelist không đổi;
  - trang đã release nằm ở **đầu** freelist, `keep` trang nóng ở **cuối**;
  - trang đã release đọc ra toàn 0; alloc lại dùng được;
  - `keep >= len` → trả 0, không đổi gì.
- **Rust đa luồng**: N thread alloc/dealloc liên tục trong khi 1 thread gọi release lặp → không panic; cuối cùng đếm tổng trang = số trang đã cấp (không mất, không trùng).
- **Go `nomt_ffi`**: mở DB tạm, ghi/đọc, `ReleaseMemory`, đọc lại → giá trị và root không đổi; gọi trên handle đã `Close()` → trả `false`, không crash.

---

## 5. Kiểm chứng sau deploy (do user chạy)

1. Deploy binary mới lên **một node** trước (đề xuất pri_1b: ít tải), sau đó pri_1a.
2. Thu thập 24h: dòng `[MEM-RELEASE]`, `HTTP-RPC-STATS` (avg/max latency) trước/sau.
3. Lưu raw vào `note/evidence/ram_release_<ngày>/`, so với baseline `note/evidence/ram_release_20261214/`.
4. Tiêu chí đạt (chỉ bằng số đo thật):
   - RSS sau dọn giảm và **không leo theo nấc** qua các burst;
   - `nomtDur`, `trimDur` không làm tăng đáng kể latency eth_call;
   - root/state giữa các node khớp (không fork).
5. Nếu xấu: tắt từng phần bằng env (`META_MEM_RELEASE_MALLOC_TRIM=0`, `META_MEM_RELEASE_NOMT=0`) hoặc toàn bộ (`META_MEM_RELEASE_EVERY_BLOCKS=0`). Riêng LIFO (3.2) là thay đổi code, rollback = binary cũ.

---

## 6. Rủi ro & giới hạn

| Rủi ro | Mức | Xử lý |
|---|---|---|
| Fork / hỏng state | Rất thấp | Chỉ đụng trang **đã free** trong freelist chung; không đụng TLS thread khác; LIFO chỉ đổi thứ tự cấp trang; không đụng dispatch commit; kích hoạt theo block, không timeout |
| `malloc_trim` gây stall | [CHƯA ĐO] | Log `trimDur`; tăng `N` hoặc tắt riêng |
| Page-fault khi dùng lại trang đã trả | Thấp | LIFO + `keep_pages` 32 MB/pool → trang lạnh chỉ bị chạm khi trang nóng cạn |
| `leaf_cache.evict()` làm tăng miss | Thấp | Chỉ đưa về đúng giới hạn cấu hình (như sau mỗi commit ghi) |
| Không giảm được hết RAM | Chắc chắn một phần | Trang kẹt TLS (~8 MB/thread/pool) và thread Go đã sinh không thu hồi được nếu chưa bật 3.5 |
| RAM hiện tại của pri_1a | — | Chỉ giảm khi chạy binary mới (restart do user quyết định) |

---

## 7. Việc còn mở

- [CHƯA ĐO] Tỷ lệ trang NOMT ở global freelist vs TLS → từ log `nomtGlobalFreeMB`/`nomtRegionsMB`, quyết định 3.5.
- [CHƯA ĐO] Block rate thực tế để chốt `N`.
- Log `[MEM-DEBUG]` có trong binary nhưng không tìm thấy file `App__*.log` trên server — cần kiểm tra file logger ghi vào đâu.
- [GIẢ THUYẾT] Thread Go tăng 18 → 73 có thể do cgo/syscall block ở thực thi block, explorer worker, I/O — cần profile riêng nếu muốn giảm số thread.
