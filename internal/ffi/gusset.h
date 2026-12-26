#ifndef GUSSET_H
#define GUSSET_H

/* Generated C bindings for Gusset Go-Rust runtime contract. */

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

/* FFI_PANIC from any call that takes a GussetHandle (a job's panic reported by
 * gusset_take, or one caught in the call itself) poisons that handle: from then
 * on gusset_submit and gusset_buf_alloc return FFI_POISONED.
 *
 * FFI_BAD_ARG means the caller's own argument was refused; correct it and call
 * again. These refusals return it, and no others do:
 *   - any export that returns a status code, given a NULL pointer it requires
 *     (a NULL status is allowed);
 *   - gusset_handle_open: pool_size above GUSSET_MAX_POOL_SIZE, a wake_handle
 *     above INT32_MAX (which a negative descriptor becomes when it is cast), or
 *     a descriptor that is not the write end of an open pipe;
 *   - gusset_submit: an inline input over GUSSET_MAX_INLINE_INPUT, a NULL
 *     input_ptr with a nonzero input_len, or CallHeader flag bits this library
 *     does not know (checked after the handle's state: a poisoned, closed or
 *     shut-down handle reports that instead);
 *   - gusset_buf_alloc: len of 0 or above GUSSET_MAX_BUFFER_BYTES.
 * Every other refusal (an unknown ticket or buffer id, a closed handle, a
 * shutting-down runtime, an engine's own error) stays FFI_ERR. Before this
 * release the pool size, descriptor, flag-bit and buffer-length refusals
 * returned FFI_ERR (DECISIONS.md 2026-10-24); a host that tested for FFI_ERR
 * there must now test for FFI_BAD_ARG.
 *
 * The exports that return nothing cannot report a refusal. Given a NULL
 * pointer they do nothing: gusset_abi_layout, gusset_alloc_stats,
 * gusset_status_free and gusset_ring_release write or free nothing, and
 * gusset_drain_logs writes nothing when out_written is NULL (with a NULL buf or
 * a len of 0 it writes 0 to out_written). gusset_abi_fields, which returns the
 * field count, skips a NULL out pointer. */
#define FFI_OK 0
#define FFI_ERR 1
#define FFI_PANIC 2
#define FFI_POISONED 3
#define FFI_BAD_ARG 4

/* Runtime error kind discriminator in FfiStatus.kind. Only runtime-originated
 * cancellations and shutdowns set a nonzero kind; untrusted engine errors
 * always carry FFI_KIND_ENGINE (0). */
#define FFI_KIND_ENGINE 0u
#define FFI_KIND_CANCELED 1u
#define FFI_KIND_DEADLINE_EXCEEDED 2u
#define FFI_KIND_SHUTDOWN 3u
#define FFI_KIND_SHUTDOWN_INCOMPLETE 4u

/* CallHeader.flags bits. Bit 0 opts a submission into the built-in diagnostic
 * engine, which selects behaviour from the first input byte. Production callers
 * never set it, so untrusted payload data cannot steer a call into a panic. */
#define GUSSET_FLAG_DIAGNOSTIC_ENGINE 1u
/* Bit 1: the caller reads completion records, not bare 8-byte tickets. With it
 * set, a successful result of at most GUSSET_INLINE_RESULT_MAX bytes arrives in
 * the pipe with its ticket and is never stored for gusset_take. Every record is
 * a whole number of native-endian u64 words, written atomically:
 *   word 0: ticket, with GUSSET_INLINE_RECORD_FLAG set if a result follows
 *   word 1: result length n, or a cancel tag (only when the flag is set)
 *   then n result bytes, zero-padded to a multiple of 8
 * If GUSSET_INLINE_RECORD_FLAG is set, GUSSET_INLINE_ERROR_FLAG is clear and
 * word 1 equals a GUSSET_INLINE_CANCEL_* value, it is not a length: the record
 * is exactly those 16 bytes, with no payload. The job was cancelled for that
 * reason, nothing is stored, and gusset_take must not be called for the ticket.
 * Compare word 1 with the tags before using it as a length.
 * Without the flag in word 0 the record is that one word, a bare ticket: take
 * the outcome with gusset_take as usual. A host that leaves this bit clear on
 * every submission only ever sees bare tickets. The library may deliver a
 * bare ticket for any job, including when the pipe could not be grown to hold
 * pool_size records of GUSSET_INLINE_RECORD_MAX bytes. */
#define GUSSET_FLAG_INLINE_COMPLETION 2u
/* Bit 2: the caller wants per-call worker timings in the completion ring slot
 * (bytes 8..32, see GussetRing). When clear, workers skip the end-of-execution
 * clock read and store nothing there. */
#define GUSSET_FLAG_TELEMETRY 4u
/* Bit 3: the caller reads inline error records. With it set, an engine error whose
 * message is at most GUSSET_INLINE_RESULT_MAX bytes arrives in the record, in
 * the pipe or a ring slot, and is never stored for gusset_take:
 *   word 0: ticket | GUSSET_INLINE_RECORD_FLAG | GUSSET_INLINE_ERROR_FLAG
 *   word 1: domain_code in the high 32 bits, message length n in the low 32
 *   then n message bytes, zero-padded to a multiple of 8
 * It stands for FFI_ERR with FFI_KIND_ENGINE, as gusset_take would report it.
 * Longer errors and panics stay bare tickets. Cancellations do not depend on
 * this bit: bit 1 alone selects the inline cancel record described there. */
#define GUSSET_FLAG_INLINE_ERROR 8u
/* Bit 4 is assigned and refused until this library implements it:
 * 4 streaming. */
/* Bit 5: the caller initializes *out_ptr and *out_len on entry to gusset_take
 * with a writable scratch buffer. For a non-empty JobResult::Ok that fits
 * (*out_ptr != NULL && *out_len >= len), gusset_take copies the bytes directly
 * into *out_ptr, writes *out_buf_id = 0 and *out_len = len, leaves *out_ptr
 * unchanged, and allocates no registry buffer. Otherwise it falls back to
 * allocating a registry buffer as usual. Hosts that leave this bit clear may
 * pass uninitialized *out_ptr and *out_len, which gusset_take never reads. */
#define GUSSET_FLAG_TAKE_COPY_OUT 32u
/* Bits 8..15: W3C Trace Context 8-bit trace-flags byte (bit 8 is sampled, 0x01). */
#define GUSSET_FLAG_TRACE_FLAGS_SHIFT 8u
#define GUSSET_FLAG_TRACE_FLAGS_MASK (255u << 8)
#define GUSSET_INLINE_RECORD_FLAG (1ull << 63)
#define GUSSET_INLINE_ERROR_FLAG (1ull << 62)
#define GUSSET_INLINE_RESULT_MAX 80u
#define GUSSET_INLINE_RECORD_MAX 96u
/* Cancel tags: word 1 of an inline record for a cancelled job (see bit 1). They
 * stand for FFI_KIND_CANCELED, FFI_KIND_DEADLINE_EXCEEDED and FFI_KIND_SHUTDOWN. */
#define GUSSET_INLINE_CANCEL_EXPLICIT ((1ull << 63) | 1ull)
#define GUSSET_INLINE_CANCEL_DEADLINE ((1ull << 63) | 2ull)
#define GUSSET_INLINE_CANCEL_SHUTDOWN ((1ull << 63) | 3ull)
/* Largest record a ring slot holds. GUSSET_INLINE_RECORD_MAX stays the pipe's. */
#define GUSSET_RING_RECORD_MAX 96u

/* Limits and encodings a C host must honour. tests/rust/constants_match.rs checks
 * each against the Rust constant and the Go constant that mirror it. */

/* Largest pool gusset_handle_open accepts; larger is refused, not clamped. The
 * completion pipe must be able to hold 8 bytes per worker (grown on Linux), and
 * GUSSET_INLINE_RECORD_MAX per worker for inline completions to be used. Linux
 * counts whole pages for those: a page holds page / GUSSET_INLINE_RECORD_MAX
 * records, because a small write is not split across two pages. */
#define GUSSET_MAX_POOL_SIZE 1024u
/* High-bit flag ORed into gusset_handle_open's pool_size argument: disables the
 * Rust worker pool's spin-before-park polling loop so idle workers park on the
 * condvar immediately (SpinLowCPU). */
#define GUSSET_OPEN_FLAG_NO_SPIN (1u << 31)
/* Largest inline input gusset_submit copies; larger returns FFI_BAD_ARG, as
 * does a NULL input_ptr with a nonzero input_len. Use a buffer instead. */
#define GUSSET_MAX_INLINE_INPUT 4096u
/* Largest single Rust-owned buffer. */
#define GUSSET_MAX_BUFFER_BYTES 1073741824ull
/* Set on gusset_take's out_buf_id when the id is the result's own buffer,
 * which the caller frees (gusset_buf_free) once it has consumed the bytes.
 * Clear the bit before using the id. Ids are always below this bit. The bit
 * only says where the buffer came from: an id without it is a buffer too, and
 * is freed the same way (see gusset_take). */
#define GUSSET_TAKE_OWNED_FLAG (1ull << 63)
/* Ticket and buffer ids stay below 2^62. Bit 62 of a record's ticket word is
 * GUSSET_INLINE_ERROR_FLAG. */

/* CallHeader. The field is named `reserved` but it is the engine dispatch opcode (0 = global handler).
 * Unknown flag bits are refused. */
typedef struct {
    uint8_t trace_id[16];
    uint8_t span_id[8];
    uint64_t timeout_ns;
    uint32_t flags;
    uint32_t reserved;
} CallHeader;

/* Every FfiStatus* parameter may be NULL; the function returns the same code
 * either way. A non-NULL status is overwritten on every call without freeing
 * what it held, so pass each failed status to gusset_status_free before
 * reusing it. msg is UTF-8, at most about 32 KiB, and may contain NUL bytes;
 * file is static and never freed. domain_code is the engine's own error code, or
 * 0 when it set none. */
typedef struct {
    int32_t code;
    uint32_t kind;
    uint8_t* msg;
    size_t msg_len;
    const uint8_t* file;
    size_t file_len;
    uint32_t line;
    uint32_t domain_code;
} FfiStatus;

/* Sizes and aligns are ordered: CallHeader, FfiStatus, AbiLayout, AllocStats. */
typedef struct {
    uint32_t version;
    uint32_t sizes[4];
    uint32_t aligns[4];
} AbiLayout;

/* device_live_bytes is what engines report as live in device memory, which no
 * allocator sees. unified_device_bytes is the part of it that shares physical RAM
 * with the host. */
typedef struct {
    size_t live_bytes;
    size_t peak_bytes;
    size_t alloc_count;
    size_t device_live_bytes;
    size_t unified_device_bytes;
} AllocStats;

typedef struct GussetHandle GussetHandle;

/* Shared-memory completion ring (gusset_handle_ring). Optional: a host that
 * never attaches one reads every completion from the pipe as described under
 * GUSSET_FLAG_INLINE_COMPLETION.
 *
 * Once attached, completions are published into slots instead of the pipe.
 * Slot i (at slots + i * GUSSET_RING_SLOT_BYTES) starts with a native-endian
 * u64 sequence number, then the job's telemetry: u64 queue_delay_ns, u64
 * exec_ns, u32 worker_id and u32 outcome_flags, at the offsets below. It is
 * written only for a job submitted with GUSSET_FLAG_TELEMETRY; for any other it
 * holds whatever an earlier job left. Then, at GUSSET_RING_SLOT_OFF_RECORD, one
 * completion record in the pipe format (a bare ticket, or an inline record) of
 * at most GUSSET_RING_RECORD_MAX bytes. Check
 * the u64 at shared + GUSSET_RING_OFF_SLOT_BYTES against GUSSET_RING_SLOT_BYTES
 * before reading a slot.
 * The single reader keeps a private position `head`, starting at 0:
 *   slot = slots[head & (capacity - 1)]
 *   if atomic_load_acquire(slot.seq) == head + 1:
 *       read the record and any telemetry, then atomic_store_release(slot.seq, head + capacity)
 *       and head += 1
 *   otherwise the ring is empty.
 * `waiting` (u32 at shared + GUSSET_RING_OFF_WAITING) holds a parked flag in
 * bit 0 and, in bits 1..31, a count of wake tokens whose pipe write failed.
 * Before blocking on the pipe the reader must set bit 0 with a sequentially
 * consistent atomic read-modify-write (e.g. Go's `atomic.OrUint32`, which
 * lowers to `LDSETALW` on ARM64 so it cannot reorder past the ring re-check; a
 * plain store-release such as `STLRW` is insufficient), re-check the ring, and
 * only then block. The first worker to publish after that clears bit 0 and
 * writes one wake token: 8 zero bytes ("ticket 0", never a real ticket), which
 * the reader discards. If the reader clears `waiting` itself with an atomic
 * swap whose result has bit 0 clear, a worker took the flag and a token is on
 * its way, unless its write failed: each failed write adds 1 to the count
 * (2 to the word), possibly after that swap, and that token never arrives.
 * A record that finds the ring full goes
 * through the pipe, after which the u64 at shared + GUSSET_RING_OFF_OVERFLOW
 * is incremented. capacity is at least the pool size, so a host that holds at
 * most pool_size unread completions never overflows. */
typedef struct GussetRing GussetRing;
#define GUSSET_RING_OFF_CAPACITY 0u
#define GUSSET_RING_OFF_SLOT_BYTES 8u
#define GUSSET_RING_OFF_WAITING 64u
#define GUSSET_RING_OFF_OVERFLOW 128u
#define GUSSET_RING_SLOT_BYTES 128u
#define GUSSET_RING_SLOT_OFF_QUEUE_DELAY_NS 8u
#define GUSSET_RING_SLOT_OFF_EXEC_NS 16u
#define GUSSET_RING_SLOT_OFF_WORKER_ID 24u
#define GUSSET_RING_SLOT_OFF_OUTCOME_FLAGS 28u
#define GUSSET_RING_SLOT_OFF_RECORD 32u

/* Outcome bits in a slot's outcome_flags (GUSSET_FLAG_TELEMETRY). */
#define GUSSET_TELEMETRY_OUTCOME_OK 1u
#define GUSSET_TELEMETRY_OUTCOME_BUFFER 2u
#define GUSSET_TELEMETRY_OUTCOME_ERR 4u
#define GUSSET_TELEMETRY_OUTCOME_PANIC 8u
#define GUSSET_TELEMETRY_OUTCOME_CANCELLED 16u
#define GUSSET_TELEMETRY_OUTCOME_DEADLINE 32u
#define GUSSET_TELEMETRY_OUTCOME_INLINE 64u

void gusset_abi_layout(AbiLayout* out);
/* Named-field offsets and sizes of the four structs above, in declaration
 * order: CallHeader, FfiStatus, AbiLayout, AllocStats. Writes min(cap, count)
 * entries into each non-null pointer and returns the full field count. */
uint32_t gusset_abi_fields(uint32_t* offsets, uint32_t* sizes, uint32_t cap);
int32_t gusset_init(void);
/* FFI_OK: drained. FFI_ERR: drain budget expired with work in flight.
 * FFI_PANIC: shutdown itself panicked; drain state unknown. */
int32_t gusset_shutdown(uint32_t drain_ms);
/* wake_handle is the write end of the completion pipe: on Unix, its descriptor. */
int32_t gusset_handle_open(uint32_t pool_size, uintptr_t wake_handle, GussetHandle** out_handle, FfiStatus* status);
int32_t gusset_handle_close(GussetHandle* handle, FfiStatus* status);
int32_t gusset_submit(GussetHandle* handle, const CallHeader* header, const uint8_t* input_ptr, size_t input_len, uint64_t buffer_id, uint64_t* out_ticket, FfiStatus* status);
/* Takes the result of a completed ticket. On FFI_OK, *out_buf_id is 0 or the id
 * of a Rust-owned result buffer.
 * Every nonzero out_buf_id, flagged or not, is released with gusset_buf_free(id & ~GUSSET_TAKE_OWNED_FLAG).
 * A result of 4096 bytes or less comes back without the flag, in a registry buffer
 * that stays until that free or gusset_handle_close (or copied directly into
 * *out_ptr with *out_buf_id == 0 when the ticket set GUSSET_FLAG_TAKE_COPY_OUT
 * and the caller-supplied buffer fit).
 * An out_buf_id of 0 with a NULL out_ptr means an empty result.
 * The out_ptr stays valid until that free. */
int32_t gusset_take(GussetHandle* handle, uint64_t ticket, uint64_t* out_buf_id, uint8_t** out_ptr, size_t* out_len, FfiStatus* status);
/* FFI_OK whether or not the ticket still had a live job: whether it was
 * found is not reported. */
int32_t gusset_cancel(GussetHandle* handle, uint64_t ticket, FfiStatus* status);
/* Attaches the completion ring. *out_ring owns the ring memory, which stays
 * valid after gusset_handle_close until gusset_ring_release(*out_ring). */
int32_t gusset_handle_ring(GussetHandle* handle, const GussetRing** out_ring, const uint8_t** out_shared, const uint8_t** out_slots, uint64_t* out_capacity, FfiStatus* status);
void gusset_ring_release(const GussetRing* ring);
/* FFI_OK; how many jobs were cancelled is not reported. */
int32_t gusset_cancel_all(GussetHandle* handle, FfiStatus* status);
void gusset_status_free(FfiStatus* status);
void gusset_alloc_stats(AllocStats* out);
/* Copies whole '\n'-terminated lines while they fit; a single line longer
 * than len is split on a UTF-8 character boundary. A partial fill does not
 * mean the ring is empty: drain until *out_written is 0. */
void gusset_drain_logs(uint8_t* buf, size_t len, size_t* out_written);
/* Commits len bytes, zero-filled, per call: any len from 1 to
 * GUSSET_MAX_BUFFER_BYTES (1 GiB) is accepted, and 0 or a larger len is refused
 * with FFI_BAD_ARG before anything is allocated. There is no cap below that and no
 * budget across calls (the Go wrapper's WithBufferBudget is opt-in and is not
 * applied here), so a C host that takes len from untrusted input must cap it
 * itself. */
int32_t gusset_buf_alloc(GussetHandle* handle, size_t len, uint64_t* out_id, uint8_t** out_ptr, FfiStatus* status);
int32_t gusset_buf_free(GussetHandle* handle, uint64_t id, FfiStatus* status);

#ifdef __cplusplus
}
#endif

#endif /* GUSSET_H */
