#pragma once

#include <stdbool.h>
#include <stddef.h> // Cho size_t (mặc dù không trực tiếp dùng ở đây)

// Struct này phải khớp HOÀN TOÀN với struct trong khối CGO của Go
typedef struct {
  unsigned char *address_ptr;
  int address_len; // Sẽ là 20
  unsigned char *log_data_ptr;
  int log_data_len;
} LogReplayEntryC;

#ifdef __cplusplus
extern "C" {
#endif
struct ExecuteResult {
  char b_exitReason;
  char b_exception;
  char *b_exmsg;
  int length_exmsg;

  char *b_output;
  int length_output;

  // *** Sửa đổi full_db_hash ***
  char **full_db_hash;     // Mảng các con trỏ (mỗi con trỏ tới Address + Hash)
  int length_full_db_hash; // Số lượng cặp (Address, Hash)
  int *length_full_db_hashes; // Mảng chứa độ dài của mỗi cặp (sẽ là 64)

  // Logs (Thêm mới)
  char *
      *full_db_logs; // Mảng con trỏ (mỗi con trỏ tới Address + Serialized Log)
  int length_full_db_logs;       // Số lượng cặp (Address, Log)
  int *length_full_db_logs_data; // Mảng chứa độ dài của mỗi cặp (32 +
                                 // serialized log size)

  char **b_add_balance_change;
  int length_add_balance_change;

  char **b_nonce_change;
  int length_nonce_change;

  char **b_sub_balance_change;
  int length_sub_balance_change;

  char **b_code_change;
  int length_code_change;
  int *length_codes;

  char **b_storage_change;
  int length_storage_change;
  int *length_storages;

  char **b_storage_read;
  int length_storage_read;
  int *length_storages_read;

  char *b_logs;
  int length_logs;

  // TEE-packaging B2 (note/tee_core_packaging_plan.md): everything the
  // interpreter logged via NativeLogger during this call (previously sent
  // live to Go via GoLogString/GoLogBytes callbacks), packed as repeated
  // [4-byte LE flag][4-byte LE msg_len][msg bytes] records in call order.
  // May be NULL (length 0) if nothing was logged. See MyLogger's doc
  // comment (my_logger.h) and processResult()'s (mvm_linker.cpp).
  char *b_native_logs;
  int length_native_logs;

  unsigned long long gas_used;

  // Execution gas before the refund and the raw EIP-3529 refund counter: the caller applies the exact refund cap
  // (a fifth of the total gas used, intrinsic gas included).
  unsigned long long gas_pre_refund;
  unsigned long long gas_refund;
};

// TEE-packaging B1 (note/tee_core_packaging_plan.md) context parameters,
// appended to deploy/call/execute's existing signatures — the 3 entry
// points that run the interpreter and can therefore reach CHAINID/BLOBHASH/
// BLOBBASEFEE/the cross-chain precompile. All may be NULL (and
// blob_versioned_hashes_count may be 0), meaning "not supplied": chain_id
// then resolves to 0, no blob context, no cross-chain context — see
// ParseTxContext (mvm_linker.cpp) and BlockContext (mvm/block_context.h)
// for the exact semantics.
//   b_chain_id:               32 bytes big-endian, or NULL
//   b_blob_versioned_hashes:  flat array of blob_versioned_hashes_count
//                              32-byte hashes, or NULL
//   b_blob_base_fee:          32 bytes big-endian, or NULL
//   b_cross_chain_sender:     20 bytes, or NULL (NULL = not a cross-chain
//                              precompile call)
//   b_cross_chain_source_id:  8 bytes big-endian uint64, or NULL
//   b_block_hashes:           flat array of block_hashes_count 32-byte
//                              hashes (index 0 = hash of block
//                              (current_number - 1), i.e. most recent
//                              first), or NULL — only ever non-NULL when
//                              the executing bytecode contains opcode 0x40
//                              (BLOCKHASH), see HasBlockhashOpcode
//                              (mvm_api.go); fetching this eagerly on every
//                              call regardless of use would be real,
//                              avoidable overhead unlike the other fields
#define MVM_B1_CONTEXT_PARAMS                                                \
  unsigned char *b_chain_id, unsigned char *b_blob_versioned_hashes,         \
      int blob_versioned_hashes_count, unsigned char *b_blob_base_fee,       \
      unsigned char *b_cross_chain_sender,                                   \
      unsigned char *b_cross_chain_source_id,                                \
      unsigned char *b_block_hashes, int block_hashes_count,                  \
      unsigned char *b_access_list, int access_list_size

struct ExecuteResult *deploy(
    // transaction data
    unsigned char *b_caller_address, unsigned char *b_contract_constructor,
    int contract_constructor_length, unsigned char *b_amount,
    unsigned long long gas_price, unsigned long long gas_limit,
    // block context data
    unsigned long long block_prevrandao, unsigned long long block_gas_limit,
    unsigned long long block_time, unsigned long long block_base_fee,
    unsigned char *b_block_number, unsigned char *b_block_coinbase,
    unsigned char *mvmId, unsigned char *b_tx_hash, bool is_debug,
    bool is_cache, bool is_off_chain, MVM_B1_CONTEXT_PARAMS);

struct ExecuteResult *call(
    // transaction data
    unsigned char *b_caller_address, unsigned char *b_contract_address,
    unsigned char *b_input, int length_input, unsigned char *b_amount,
    unsigned long long gas_price, unsigned long long gas_limit,
    // block context data
    unsigned long long block_prevrandao, unsigned long long block_gas_limit,
    unsigned long long block_time, unsigned long long block_base_fee,
    unsigned char *b_block_number, unsigned char *b_block_coinbase,
    unsigned char *mvmId, bool readOnly, unsigned char *b_tx_hash,
    bool is_debug,
    unsigned char
        *b_related_addresses,    // Flatten array: addr1(20) + addr2(20) + ...
    int related_addresses_count, // Số lượng addresses
    bool is_off_chain, MVM_B1_CONTEXT_PARAMS);

struct ExecuteResult *execute(
    // transaction data
    unsigned char *b_caller_address, unsigned char *b_contract_address,
    unsigned char *b_input, int length_input, unsigned char *b_amount,
    unsigned long long gas_price, unsigned long long gas_limit,
    // block context data
    unsigned long long block_prevrandao, unsigned long long block_gas_limit,
    unsigned long long block_time, unsigned long long block_base_fee,
    unsigned char *b_block_number, unsigned char *b_block_coinbase,
    unsigned char *mvmId, unsigned char *b_tx_hash, bool is_debug,
    unsigned char
        *b_related_addresses,   // Flatten array: addr1(20) + addr2(20) + ...
    int related_addresses_count, // Số lượng addresses
    bool is_cache,                // Thêm is_cache
    MVM_B1_CONTEXT_PARAMS
);

typedef struct {
  unsigned char *b_caller_address;
  unsigned char *b_contract_address;
  unsigned char *b_input;
  int length_input;
  unsigned char *b_amount;
  unsigned long long gas_price;
  unsigned long long gas_limit;
  unsigned char *b_tx_hash;
  bool is_debug;
  unsigned char *b_related_addresses;
  int related_addresses_count;
} ExecuteBatchInputC;

typedef struct {
  struct ExecuteResult **results;
  int num_results;
} ExecuteBatchResultC;

ExecuteBatchResultC *
executeBatch(ExecuteBatchInputC *inputs, int num_inputs,
             // block context data
             unsigned long long block_prevrandao,
             unsigned long long block_gas_limit, unsigned long long block_time,
             unsigned long long block_base_fee, unsigned char *b_block_number,
             unsigned char *b_block_coinbase, unsigned char *mvmId);
struct ExecuteResult *processNativeMintBurn(
    unsigned char *b_from, unsigned char *b_to, unsigned char *b_amount,
    unsigned long long operation_type, // 0: mint, 1: burn
    unsigned long long gas_price, unsigned long long gas_limit,
    unsigned long long block_prevrandao, unsigned long long block_gas_limit,
    unsigned long long block_time, unsigned long long block_base_fee,
    unsigned char *b_block_number, unsigned char *b_block_coinbase,
    unsigned char *mvmId,
    bool is_cache);
struct ExecuteResult *
sendNative(unsigned char *b_from, unsigned char *b_to, unsigned char *b_amount,
           unsigned long long gas_price, unsigned long long gas_limit,
           unsigned long long block_prevrandao,
           unsigned long long block_gas_limit, unsigned long long block_time,
           unsigned long long block_base_fee, unsigned char *b_block_number,
           unsigned char *b_block_coinbase, unsigned char *mvmId,
           bool is_cache);

struct ExecuteResult *
noncePlusOne(unsigned char *b_from, unsigned long long gas_price,
             unsigned long long gas_limit, unsigned long long block_prevrandao,
             unsigned long long block_gas_limit, unsigned long long block_time,
             unsigned long long block_base_fee, unsigned char *b_block_number,
             unsigned char *b_block_coinbase, unsigned char *mvmId,
             bool is_cache);

extern int commit_full_db(unsigned char *mvmId, unsigned char *txHashes, int numHashes);
extern int revert_full_db(unsigned char *mvmId);
extern void clear_xapian_tx_buffer(unsigned char *b_tx_hash);
extern void commit_xapian_tx_buffer(unsigned char *b_tx_hash);
extern int ReplayFullDbLogs(LogReplayEntryC *entries, int num_entries);
extern int ReplayFullDbLogsAtBlock(LogReplayEntryC *entries, int num_entries, unsigned long long block_number);

struct Extension_return {
  unsigned char *data_p;
  int data_size;
};

struct Value_return {
  unsigned char *data_p;
  int data_size;
  bool success;
};

void freeResult(struct ExecuteResult *);

void freeBatchResult(ExecuteBatchResultC *);

void freePendingResult();

#ifdef MVM_LINKER_BUILD
enum StorageStatus {
    STORAGE_SUCCESS = 0,
    STORAGE_NOT_FOUND = 1,
    STORAGE_SUSPEND = 2
};

struct GetStorageValue_return {
  unsigned char *value;
  int status;
};
#endif

extern struct GlobalStateGet_return GlobalStateGet(unsigned char *mvmId,
                                                   unsigned char *);
extern struct GetStorageValue_return
GetStorageValue(unsigned char *mvmId, unsigned char *, unsigned char *);
extern void ClearProcessingPointers(unsigned char *mvmId);
extern struct Extension_return ExtensionCallGetApi(unsigned char *, int);
extern struct Extension_return ExtensionExtractJsonField(unsigned char *, int);
extern struct Extension_return ExtensionBlst(unsigned char *, int);
extern struct Extension_return ExtensionGetOrCreateSimpleDb(unsigned char *,
                                                            int,
                                                            unsigned char *,
                                                            unsigned char *);
extern struct Value_return GetBlockHash(int);
extern struct Value_return GetChainId();
extern struct Value_return GetCrossChainSender(unsigned char *mvmId);
extern struct Value_return GetCrossChainSourceId(unsigned char *mvmId);
// EIP-4844: BLOBHASH/BLOBBASEFEE context is per-transaction/per-block, so
// (unlike GetChainId) these need mvmId to look up the right MVMApi instance
// — same reasoning as GetCrossChainSender above. index is the BLOBHASH stack
// argument; out-of-range returns success=false, which the caller treats as 0
// (see EIP-4844's BLOBHASH out-of-range rule).
extern struct Value_return GetBlobHash(unsigned char *mvmId, unsigned long long index);
extern struct Value_return GetBlobBaseFee(unsigned char *mvmId);

// XapianManager::pruneOldVersions() support (background cleaner_thread, no
// mvmId/BlockContext available — same pre-B1-style mid-flight callback as
// GetChainId() above). Both return an 8-byte big-endian uint64 in data_p;
// success=false means "treat as unavailable" (caller must no-op, not assume 0).
extern struct Value_return GetXapianPruneRetentionBlocks();
extern struct Value_return GetCurrentBlockNumberForXapianPrune();

// Redirect C++ cout/cerr sang file log riêng
// name: tên process (ví dụ "master", "sub-write") → tạo file mvm_cpp_{name}.log
void InitCppFileLog(const char *log_dir, const char *name);
void CloseCppFileLog();

extern void SetXapianBasePath(const char *path);

// 2026-08-20 (plan §9.26/§9.27): the interpreter's saveDebugInfo() (called
// from processor.cpp's dispatch() whenever a tx's is_debug flag is set)
// does real filesystem I/O (std::filesystem::create_directories(),
// std::ofstream) to write a per-opcode trace to ./tx_debug/ -- fine on the
// normal cgo/Go path (real disk), but the secure-world TA build has no
// POSIX filesystem at all (see CLAUDE.md's standing note on this). Calling
// it there was a genuine, confirmed-on-hardware NULL ptr crash (root
// -caused via bracketing prints across several rounds -- see memory
// mvm-ta-evm-interpreter-nullptr-crash), not just a graceful ENOSYS, the
// very first time ANY tx actually executed real contract bytecode with
// is_debug=1 (never exercised by a pure native-transfer tx, since that
// never enters the interpreter's dispatch loop at all). Defaults to
// enabled (true) -- matches the cgo/Go path's existing behavior exactly,
// zero change there. mvm_ta_main.cpp calls this once at startup with
// false, before servicing any request.
extern void MVM_SetDebugFileLoggingEnabled(bool enabled);

extern void GoLogString(int, char *);
extern void GoLogBytes(int, unsigned char *, int);

struct ExecuteResult *testMemLeak();
void testMemLeakGS(int total_address, unsigned char *b_addresses);
// void free_global_state(unsigned char *mvmId);
void clearAllStateInstances();
void updateStateNonce(unsigned char *b_address, unsigned long long nonce);
void updateStateBalance(unsigned char *b_address, unsigned char *b_balance);
extern void MVM_cancelTransaction(unsigned char *mvmId);
extern void MVM_commitAllXapian();
extern void MVM_commitAllXapianAtBlock(unsigned long long block_number);
extern int MVM_rollbackXapianAboveBlock(unsigned long long target_block);
extern void MVM_clearAllXapianTxBuffers();
extern void MVM_destroyAllXapianInstances();

struct ExportedXapianLog {
  unsigned char address[20];
  char *logs;
  int logs_length;
};

struct ExportedXapianLogArray {
  struct ExportedXapianLog *data;
  int count;
};

struct MvmNativeMemoryStats {
  unsigned long long uordblks;
  unsigned long long fordblks;
  unsigned long long hblkhd;
  unsigned long long xapian_instances;
};

extern struct MvmNativeMemoryStats MVM_GetNativeMemoryStats();

extern struct ExportedXapianLogArray MVM_exportAllXapianLogs();
extern void MVM_freeExportedXapianLogs(struct ExportedXapianLogArray array);
extern void clear_xapian_tx_buffer(unsigned char *b_tx_hash);
extern void commit_xapian_tx_buffer(unsigned char *b_tx_hash);
extern void clear_xapian_tx_buffer_batch(unsigned char *b_tx_hashes, int count);
extern void commit_xapian_tx_buffer_batch(unsigned char *b_tx_hashes, int count);

#ifdef __cplusplus
}
#endif
