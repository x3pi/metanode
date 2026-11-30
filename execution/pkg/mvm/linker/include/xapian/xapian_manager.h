// linker/include/xapian/xapian_manager.h
#ifndef XAPIAN_MANAGER_H
#define XAPIAN_MANAGER_H

#include <xapian.h>
#include <iostream>
#include <vector>
#include <map>
#include <tbb/concurrent_hash_map.h>
#include <memory>
#include <unordered_map>
#include <unordered_set>
#include <shared_mutex>
#include <sstream>
#include <condition_variable>
#include <atomic>
#include <filesystem>
#include <chrono>     // Needed for time_point
#include <mutex>      // Needed for mutex
#include <string>     // Needed for std::string
#include <vector>     // Needed for std::vector
#include <functional> // Needed for std::hash
#include <optional>   // Needed for undo_snapshot_ (InMemory-mode revert, see plan §9.29)
#include <cerrno>
#include <system_error>
#if defined(__linux__) && defined(__GLIBC__)
#include <pthread.h>
#endif
#include <mvm/address.h>
#include "xapian_log.h" // <-- Include file định nghĩa LogEntry
class XapianRegistry; // Forward declaration

// Writer-preferring reader-writer lock with per-thread reader reentrancy safety:
// glibc's default std::shared_mutex uses PTHREAD_RWLOCK_PREFER_READER_NP, which
// allows continuous parallel RPC eth_call readers to starve block-commit writers
// (replay_log / commit_changes / compactInPlace). Using writer preference ensures
// consensus block commits never stall behind continuous read spam, while the
// thread_local reader depth table prevents nested shared_lock acquisitions on the
// same thread from deadlocking when a writer is queued.
class WriterPreferredSharedMutex {
#if defined(__linux__) && defined(__GLIBC__)
  pthread_rwlock_t rwlock_;

  struct ReaderSlot {
    const WriterPreferredSharedMutex* mtx = nullptr;
    uint32_t depth = 0;
  };
  struct ThreadReaderState {
    static constexpr size_t kInlineSlots = 8;
    ReaderSlot inline_slots[kInlineSlots]{};
    std::vector<ReaderSlot> overflow_slots;

    uint32_t* find(const WriterPreferredSharedMutex* m) noexcept {
      for (size_t i = 0; i < kInlineSlots; ++i) {
        if (inline_slots[i].mtx == m) return &inline_slots[i].depth;
      }
      for (auto& s : overflow_slots) {
        if (s.mtx == m) return &s.depth;
      }
      return nullptr;
    }

    void insert_new(const WriterPreferredSharedMutex* m) {
      for (size_t i = 0; i < kInlineSlots; ++i) {
        if (inline_slots[i].mtx == nullptr) {
          inline_slots[i].mtx = m;
          inline_slots[i].depth = 1;
          return;
        }
      }
      overflow_slots.push_back(ReaderSlot{m, 1});
    }

    bool decrement_and_check_zero(const WriterPreferredSharedMutex* m) noexcept {
      for (size_t i = 0; i < kInlineSlots; ++i) {
        if (inline_slots[i].mtx == m) {
          if (--inline_slots[i].depth == 0) {
            inline_slots[i].mtx = nullptr;
            return true;
          }
          return false;
        }
      }
      for (size_t i = 0; i < overflow_slots.size(); ++i) {
        if (overflow_slots[i].mtx == m) {
          if (--overflow_slots[i].depth == 0) {
            overflow_slots[i] = overflow_slots.back();
            overflow_slots.pop_back();
            return true;
          }
          return false;
        }
      }
      return true;
    }
  };

  static ThreadReaderState& tls_state() {
    thread_local ThreadReaderState state;
    return state;
  }

public:
  WriterPreferredSharedMutex() {
    pthread_rwlockattr_t attr;
    pthread_rwlockattr_init(&attr);
    pthread_rwlockattr_setkind_np(&attr, PTHREAD_RWLOCK_PREFER_WRITER_NONRECURSIVE_NP);
    pthread_rwlock_init(&rwlock_, &attr);
    pthread_rwlockattr_destroy(&attr);
  }
  ~WriterPreferredSharedMutex() { pthread_rwlock_destroy(&rwlock_); }
  WriterPreferredSharedMutex(const WriterPreferredSharedMutex&) = delete;
  WriterPreferredSharedMutex& operator=(const WriterPreferredSharedMutex&) = delete;

  void lock() {
    int rc = pthread_rwlock_wrlock(&rwlock_);
    if (rc != 0) {
      throw std::system_error(rc, std::system_category(), "pthread_rwlock_wrlock");
    }
  }
  bool try_lock() { return pthread_rwlock_trywrlock(&rwlock_) == 0; }
  void unlock() { pthread_rwlock_unlock(&rwlock_); }

  void lock_shared() {
    auto& st = tls_state();
    if (uint32_t* d = st.find(this)) {
      ++(*d);
      return;
    }
    int rc = 0;
    do {
      rc = pthread_rwlock_rdlock(&rwlock_);
    } while (rc == EAGAIN);
    if (rc != 0) {
      throw std::system_error(rc, std::system_category(), "pthread_rwlock_rdlock");
    }
    try {
      st.insert_new(this);
    } catch (...) {
      pthread_rwlock_unlock(&rwlock_);
      throw;
    }
  }

  bool try_lock_shared() {
    auto& st = tls_state();
    if (uint32_t* d = st.find(this)) {
      ++(*d);
      return true;
    }
    if (pthread_rwlock_tryrdlock(&rwlock_) == 0) {
      try {
        st.insert_new(this);
      } catch (...) {
        pthread_rwlock_unlock(&rwlock_);
        throw;
      }
      return true;
    }
    return false;
  }

  void unlock_shared() {
    auto& st = tls_state();
    if (st.decrement_and_check_zero(this)) {
      pthread_rwlock_unlock(&rwlock_);
    }
  }
#else
  std::shared_mutex fallback_;
public:
  void lock() { fallback_.lock(); }
  bool try_lock() { return fallback_.try_lock(); }
  void unlock() { fallback_.unlock(); }
  void lock_shared() { fallback_.lock_shared(); }
  bool try_lock_shared() { return fallback_.try_lock_shared(); }
  void unlock_shared() { fallback_.unlock_shared(); }
#endif
};

struct DocumentInfo {
  std::string data;
  std::string author;
  std::string content;
};

class XapianManager {
public:
  mvm::Address address;

  // --- Static members and Singleton ---
  static std::unordered_map<std::string, std::shared_ptr<XapianManager>> instances;
  static std::shared_mutex instances_mutex;
  // static std::string DB_PATH;
  static std::shared_ptr<XapianManager> getInstance(const std::string &db_name,
                                                    const mvm::Address &addr,
                                                    bool isReset);
  static size_t getInstanceCount();
  static constexpr const char *LOGICAL_ID_GENERATED_PREFIX = "uuid:";
  static std::string generateUuidLogicalId();
  static bool isReservedSystemDocIdTerm(const std::string& term);
  static bool isReservedSystemPrefix(const std::string& prefix);
  static void commitAllInstances(uint64_t blockNumber);
  // Rolls back all live XapianManager instances and any uncached on-disk Xapian
  // databases under g_xapian_base_path whose committed head block exceeds
  // targetBlock. Returns >= 0 (number of databases rolled back) on success, or
  // < 0 on unrecoverable error (e.g. corrupt undo metadata or pruned history).
  static int rollbackAllAboveBlock(uint64_t targetBlock);
  // --- Member Variables ---
  Xapian::WritableDatabase db;
  bool is_db_open = true; // Theo dõi trạng thái của file descriptor db
  // Returns false when an on-disk handle is closed and could not be reopened;
  // `db` is then an empty handle that silently reads ""/0, so callers must not use it.
  bool ensure_db_open();
  void evict_handles();
  using ChangesMutex = WriterPreferredSharedMutex;
  mutable ChangesMutex changes_mutex; // Writer-preferred rwlock: cho phép nhiều reader song song, ưu tiên writer khi commit/replay

  // --- Search Database Pool ---
  // Mỗi goroutine search cần Xapian::Database riêng (không thread-safe).
  // Pool chứa sẵn MAX_CONCURRENT_SEARCHES Database objects, tái sử dụng thay vì create/destroy mỗi call.
  static constexpr int MAX_CONCURRENT_SEARCHES = 1024;
  struct SearchDbPool {
    std::vector<Xapian::Database*> pool; // Pre-created Database objects
    std::vector<uint8_t> in_use;         // Non-zero nếu DB đang được dùng
    std::vector<uint64_t> last_gen;      // Generation mà slot này đã reopen() gần nhất
    std::mutex pool_mutex;
    std::condition_variable pool_cv;
  };
  SearchDbPool search_pool;

  // --- Simple Read Database Pool ---
  // Pool lớn dành riêng cho các thao tác đọc nhẹ (get_data, get_value, get_document).
  // Tách biệt khỏi SearchDbPool để tránh bị block bởi các câu lệnh full-text search nặng nề.
  static constexpr int MAX_CONCURRENT_SIMPLE_READS = 1024;
  struct SimpleReadDbPool {
    std::vector<Xapian::Database*> pool;
    std::vector<uint8_t> in_use;
    std::vector<uint64_t> last_gen;
    std::mutex pool_mutex;
    std::condition_variable pool_cv;
  };
  SimpleReadDbPool simple_read_pool;

  // Tăng lên mỗi khi db.commit() thành công. acquireSearchDb() so sánh với
  // last_gen[i] của từng slot để biết slot đó có "cũ" hơn commit gần nhất hay
  // không, và reopen() ngay trước khi giao cho caller — bất kể lúc commit
  // slot đó đang bận hay rảnh. Nhờ vậy không còn cửa sổ race giữa
  // "commit xong nhưng slot đang bận nên bỏ qua reopen".
  std::atomic<uint64_t> db_generation{0};

  // Lấy 1 Xapian::Database từ pool (đợi nếu tất cả đang bận), tự reopen()
  // nếu slot đó đang cũ hơn generation hiện tại trước khi trả về.
  // Caller PHẢI gọi releaseSearchDb(db) sau khi xong.
  Xapian::Database* acquireSearchDb();
  void releaseSearchDb(Xapian::Database* db);

  Xapian::Database* acquireSimpleReadDb();
  void releaseSimpleReadDb(Xapian::Database* db);

  mutable std::mutex db_mutex; // Mutex to protect all operations on db

  // Thêm thành viên để lưu khóa mvmId liên kết

  // --- Constructor and Destructor ---
  XapianManager(const std::string &db_path, const mvm::Address &addr);
  ~XapianManager();

  // --- Document Operations (Log changes before execution) ---
  std::string new_document(const std::string &data, uint256_t blockNumber, const unsigned char *mvmId = nullptr, const uint256_t *txHash = nullptr);
  bool delete_document(const std::string& virtualDocId, uint256_t blockNumber, const unsigned char *mvmId = nullptr, const uint256_t *txHash = nullptr);
  std::string add_value(const std::string& virtualDocId, Xapian::valueno slot,
                          const std::string &value, bool isSerialise,
                          uint256_t blockNumber, const unsigned char *mvmId = nullptr, const uint256_t *txHash = nullptr);
  std::string add_term(const std::string& virtualDocId, const std::string &term,
                         uint256_t blockNumber, const unsigned char *mvmId = nullptr, const uint256_t *txHash = nullptr);
  std::string set_data(const std::string& virtualDocId, const std::string &data,
                         uint256_t blockNumber, const unsigned char *mvmId = nullptr, const uint256_t *txHash = nullptr);
  std::string index_text(const std::string& virtualDocId, const std::string &text_to_index,
                           Xapian::termcount wdf_inc, const std::string prefix,
                           uint256_t blockNumber, const unsigned char *mvmId = nullptr, const uint256_t *txHash = nullptr);
  Xapian::Document clone_document(const Xapian::Document &source_doc);

  // --- Read Operations ---
  std::string get_data(const std::string& virtualDocId, uint256_t blockNumber, const uint256_t *txHash = nullptr, const uint256_t *writerHash = nullptr);
  std::string get_value(const std::string& virtualDocId, Xapian::valueno slot, bool isSerialise, uint256_t blockNumber, const uint256_t *txHash = nullptr, const uint256_t *writerHash = nullptr);
  std::vector<std::string> get_terms(const std::string& virtualDocId, uint256_t blockNumber, const uint256_t *txHash = nullptr, const uint256_t *writerHash = nullptr);
  DocumentInfo get_document(const std::string& virtualDocId, uint256_t blockNumber, const uint256_t *txHash = nullptr, const uint256_t *writerHash = nullptr);
  Xapian::Document get_overlayed_document(const std::string& virtualDocIdStr, const uint256_t* txHash, const uint256_t* writerHash = nullptr, Xapian::Database* search_db = nullptr);
  static std::string normalize_docid(const std::string& id);
  void record_doc_writer_predecessor(const std::string& virtualDocId, const uint256_t& currentTxHash, const uint256_t& prevWriterHash);
  void clear_writer_predecessors_for_tx(const std::string& txHashStr);

  // --- Commit and Change Tracking ---
  bool commit_changes(uint64_t blockNumber = 0);
  bool rollbackAboveBlock(uint64_t targetBlock);
  uint64_t getCommittedHeadBlock();
  void clearAllTxBuffers();
  std::array<uint8_t, 32u> getChangeHash();
  std::vector<XapianLog::LogEntry> getChangeLogs(); // <-- Kiểu mới
  std::array<uint8_t, 32u> getCombinedTagsChangeHash();
  std::array<uint8_t, 32u> getComprehensiveStateHash();

  // --- Idle Management ---
  void touch();
  bool is_idle_for(std::chrono::minutes duration);
  bool is_evictable() const;
  // onlyIfIdle=true: re-kiểm tra idle/refcount một cách atomic (dưới cùng 1
  // lock với việc erase khỏi map) trước khi hủy, để tránh race giữa lúc
  // caller khác quyết định huỷ và lúc thực sự huỷ (TOCTOU).
  static bool destroyInstance(const std::string &db_path, bool onlyIfIdle = false); // Hàm hủy tức thì
  static void destroyAllInstances();
  bool saveAllAndCommit(uint64_t blockNumber = 0);
  bool revertUncommittedChanges();
  bool mvmCommitTransaction();
  void mvmCancelTransaction();
  void dump_all_documents(uint256_t blockNumber);

  // --- On-disk compaction (fixes unbounded Xapian B-tree growth from
  // frequent small commits; see note/XAPIAN_COMPACT_IN_PLACE.md) ---
  // Compacts the on-disk database into a fresh copy (same docids, same
  // logical content -- Xapian::DBCOMPACT_NO_RENUMBER), then atomically
  // swaps it in for `db`, all under changes_mutex so no writer/reader can
  // observe a half-swapped state. Safe to call from a background thread
  // while the node is running; no consensus impact (getComprehensiveStateHash()
  // only ever hashes comprehensive_log, never the physical db -- see that
  // function's own comment). No-ops (returns false, changes nothing) when:
  //  - running InMemory (no on-disk path to compact),
  //  - there are staged-but-uncommitted writes (has_uncommitted_writes or a
  //    non-empty comprehensive_log) -- compacting mid-transaction would race
  //    the eventual commit(),
  //  - the on-disk database is smaller than minSizeBytes (not worth the I/O),
  //  - called again before minInterval has elapsed since the last attempt
  //    (self-throttled via last_compact_attempt_ -- callers don't need their
  //    own cooldown bookkeeping).
  // On any failure (compact(), rename, or reopen), rolls back to the
  // original on-disk database and leaves `db` open and valid -- never
  // leaves the instance in a state where subsequent operations would fail.
  bool compactInPlace(size_t minSizeBytes = 1024 * 1024,
                       std::chrono::minutes minInterval = std::chrono::minutes(60));

  // --- Legacy "superseded document" cleanup (write-path that created these
  // was removed at commit 4108fe70, 2026-07-02, "replace physical docid with
  // virtual ID system" -- any document created BEFORE that commit and never
  // reset still carries permanently-orphaned entries this is the only thing
  // that ever cleans up) ---
  // Deletes every document with a value at slot 254 (the old "superseded at
  // block N" marker -- see xapian_search.cpp's read-side use of the same
  // slot for why active documents never have one) whose marked block is
  // older than (currentBlockHeight - retentionBlocks). Deterministic in
  // currentBlockHeight alone, so independent nodes running this at slightly
  // different wall-clock moments still agree on exactly which documents
  // qualify at a given block height (no consensus impact regardless, since
  // this only touches the physical db, never comprehensive_log -- see
  // getComprehensiveStateHash()'s own doc comment -- but determinism still
  // matters for nodes to converge on the same disk usage over time).
  // No-ops (returns 0, deletes nothing) when: retentionBlocks == 0 (default,
  // the OFF switch), InMemory mode, a transaction is in flight, or
  // currentBlockHeight <= retentionBlocks (nothing old enough yet). Caps
  // deletions to maxDeletePerCall per invocation so a first run against a
  // large backlog doesn't block the caller for a long time -- call
  // repeatedly (e.g. once/minute from cleaner_thread) until it returns 0.
  // Returns the number of documents actually deleted.
  size_t pruneOldVersions(uint64_t currentBlockHeight, uint64_t retentionBlocks,
                          size_t maxDeletePerCall = 500);

  // (Optional) Cung cấp getter/setter an toàn luồng nếu cần

  // Chỉ nên được gọi bởi registry


  bool replay_log(const std::vector<XapianLog::LogEntry> &log_to_replay);
  void apply_buffered_tx(const std::string& txHashStr);
  void clear_buffer(const std::string& txHashStr);

  XapianLog::ComprehensiveLog extractComprehensiveChangeLogs();
  XapianLog::ComprehensiveLog removeLogsUntilNearestEndCommand();
  std::string getDbName() const; // <-- Thêm khai báo này
  bool has_started = false;
  friend class XapianRegistry; // Cho phép Registry truy cập changes_mutex

  // --- Change Tracking ---
  XapianLog::ComprehensiveLog comprehensive_log;
  std::atomic<bool> has_uncommitted_writes{false};

private:
  // --- Idle Tracking ---
  std::chrono::steady_clock::time_point last_access_time;
  std::mutex access_mutex;

  std::string db_name; // <-- Biến lưu đường dẫn DB Xapian

  // Bản đồ lưu tạm các thao tác Xapian cho mỗi transaction (dựa trên txHash)
  std::unordered_map<std::string, XapianLog::ComprehensiveLog> tx_buffers;
  std::mutex tx_buffers_mutex;
  std::unordered_map<std::string, int> tx_counters; // Để sinh UUID tuần tự trong 1 giao dịch
  std::unordered_map<std::string, std::string> doc_writer_predecessors;
  std::unordered_map<std::string, std::vector<std::string>> tx_to_predecessor_keys;
  
  // Resolves a virtual docId (e.g. 256-bit UUID) to native Xapian uint32 docid
  Xapian::docid resolveVirtualDocId(const std::string& virtualDocIdStr, Xapian::Database* search_db = nullptr);
  
  // Áp dụng buffer vào một Xapian::Document ảo để mô phỏng (dùng khi get_data)
  void replayBufferToDocument(Xapian::Document& doc, const XapianLog::ComprehensiveLog& buffer);

  bool commitTransaction(unsigned char *txHashes, int numHashes);

  // Pre-image undo tracking for both InMemory revertUncommittedChanges() and
  // on-disk crash-recovery undo journaling (committed atomically with db.commit()
  // via Xapian database metadata). Keyed by normalized virtual docid string;
  // existed=false means "did not exist before this uncommitted batch" (undo must
  // delete it and restore next_did_). Populated lazily on first touch per docid
  // and per physical docid since the last commit/revert; cleared on commit/revert.
  struct UndoEntry {
    bool existed = false;
    Xapian::docid original_did = 0;
    std::string serialized_doc;
  };
  static constexpr size_t MAX_UNDO_BLOCKS = 64;
  std::map<std::string, UndoEntry> undo_snapshot_;
  std::unordered_set<Xapian::docid> undo_captured_dids_;
  Xapian::docid next_did_{1};
  bool has_uncommitted_prev_next_did_{false};
  Xapian::docid uncommitted_prev_next_did_{1};
  std::map<std::string, std::string> in_memory_meta_;

  void reloadNextDidLocked();
  std::string readMetaLocked(const std::string& key) const;
  void writeMetaLocked(const std::string& key, const std::string& val);

  // --- compactInPlace() self-throttling (see that method's doc comment) ---
  std::chrono::steady_clock::time_point last_compact_attempt_{}; // epoch value -> first call is never throttled
  std::mutex compact_time_mutex_;
};

#endif // XAPIAN_MANAGER_H