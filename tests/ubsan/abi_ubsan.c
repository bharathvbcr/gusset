/* C-ABI UndefinedBehaviorSanitizer boundary harness for Gusset.
 *
 * Compiled with:
 *   clang -std=c11 -Wall -Wextra -Werror -fsanitize=undefined \
 *     -fno-sanitize-recover=all -Iinternal/ffi tests/ubsan/abi_ubsan.c \
 *     target/release/libgusset.a -lpthread -ldl -lm -o target/ubsan_abi_driver
 *
 * Exercises all 17 exported C ABI functions in internal/ffi/exports.txt,
 * verifying struct sizes/alignments, named field offsets, status/enum values,
 * null-pointer boundary contracts, 64-byte buffer alignment, ring offsets,
 * and lifecycle management.
 *
 * Pass `--plant-ub` to execute a deliberate signed-integer overflow negative
 * control proving UBSan halts execution on undefined behavior.
 */

#include <limits.h>
#include <stdalign.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#include "gusset.h"

#define CHECK(cond, msg)                                                       \
    do {                                                                       \
        if (!(cond)) {                                                         \
            fprintf(stderr, "FAIL %s:%d: %s\n", __FILE__, __LINE__, (msg));    \
            return 1;                                                          \
        }                                                                      \
    } while (0)

static int check_abi_layout_and_fields(void) {
    /* Null-pointer boundary: no-op when out is NULL. */
    gusset_abi_layout(NULL);

    AbiLayout layout;
    memset(&layout, 0, sizeof(layout));
    gusset_abi_layout(&layout);
    CHECK(layout.version == 2u, "ABI version must be 2");

    CHECK(layout.sizes[0] == sizeof(CallHeader), "CallHeader size mismatch");
    CHECK(layout.sizes[1] == sizeof(FfiStatus), "FfiStatus size mismatch");
    CHECK(layout.sizes[2] == sizeof(AbiLayout), "AbiLayout size mismatch");
    CHECK(layout.sizes[3] == sizeof(AllocStats), "AllocStats size mismatch");

    CHECK(layout.aligns[0] == alignof(CallHeader), "CallHeader align mismatch");
    CHECK(layout.aligns[1] == alignof(FfiStatus), "FfiStatus align mismatch");
    CHECK(layout.aligns[2] == alignof(AbiLayout), "AbiLayout align mismatch");
    CHECK(layout.aligns[3] == alignof(AllocStats), "AllocStats align mismatch");

    /* Named field count and offsets/sizes. */
    uint32_t count = gusset_abi_fields(NULL, NULL, 0);
    CHECK(count == 17u, "expected 17 ABI manifest fields");

    uint32_t offsets[32];
    uint32_t sizes[32];
    memset(offsets, 0xFF, sizeof(offsets));
    memset(sizes, 0xFF, sizeof(sizes));
    uint32_t got = gusset_abi_fields(offsets, sizes, 32);
    CHECK(got == count, "gusset_abi_fields returned inconsistent count");

    /* CallHeader fields (0..4) */
    CHECK(offsets[0] == offsetof(CallHeader, trace_id), "CallHeader.trace_id offset");
    CHECK(offsets[1] == offsetof(CallHeader, span_id), "CallHeader.span_id offset");
    CHECK(offsets[2] == offsetof(CallHeader, timeout_ns), "CallHeader.timeout_ns offset");
    CHECK(offsets[3] == offsetof(CallHeader, flags), "CallHeader.flags offset");
    CHECK(offsets[4] == offsetof(CallHeader, reserved), "CallHeader.reserved offset");

    /* FfiStatus fields (5..10) */
    CHECK(offsets[5] == offsetof(FfiStatus, code), "FfiStatus.code offset");
    CHECK(offsets[6] == offsetof(FfiStatus, msg), "FfiStatus.msg offset");
    CHECK(offsets[7] == offsetof(FfiStatus, msg_len), "FfiStatus.msg_len offset");
    CHECK(offsets[8] == offsetof(FfiStatus, file), "FfiStatus.file offset");
    CHECK(offsets[9] == offsetof(FfiStatus, file_len), "FfiStatus.file_len offset");
    CHECK(offsets[10] == offsetof(FfiStatus, line), "FfiStatus.line offset");

    /* AbiLayout fields (11..13) */
    CHECK(offsets[11] == offsetof(AbiLayout, version), "AbiLayout.version offset");
    CHECK(offsets[12] == offsetof(AbiLayout, sizes), "AbiLayout.sizes offset");
    CHECK(offsets[13] == offsetof(AbiLayout, aligns), "AbiLayout.aligns offset");

    /* AllocStats fields (14..16) */
    CHECK(offsets[14] == offsetof(AllocStats, live_bytes), "AllocStats.live_bytes offset");
    CHECK(offsets[15] == offsetof(AllocStats, peak_bytes), "AllocStats.peak_bytes offset");
    CHECK(offsets[16] == offsetof(AllocStats, alloc_count), "AllocStats.alloc_count offset");

    return 0;
}

static int check_null_and_enum_contracts(void) {
    FfiStatus st;
    memset(&st, 0, sizeof(st));

    /* Status codes must be distinct and match documented enum values. */
    CHECK(FFI_OK == 0, "FFI_OK == 0");
    CHECK(FFI_ERR == 1, "FFI_ERR == 1");
    CHECK(FFI_PANIC == 2, "FFI_PANIC == 2");
    CHECK(FFI_POISONED == 3, "FFI_POISONED == 3");
    CHECK(FFI_BAD_ARG == 4, "FFI_BAD_ARG == 4");

    /* Void exports tolerate NULL. */
    gusset_status_free(NULL);
    gusset_alloc_stats(NULL);
    gusset_ring_release(NULL);
    gusset_drain_logs(NULL, 0, NULL);

    size_t written = 123;
    gusset_drain_logs(NULL, 0, &written);
    CHECK(written == 0, "drain_logs(NULL, 0, &written) must write 0");

    /* Handle exports reject NULL handle / out pointers with FFI_BAD_ARG. */
    CHECK(gusset_handle_open(1, -1, NULL, &st) == FFI_BAD_ARG, "open(NULL out_handle)");
    gusset_status_free(&st);

    CHECK(gusset_handle_close(NULL, &st) == FFI_BAD_ARG, "close(NULL)");
    gusset_status_free(&st);

    CHECK(gusset_submit(NULL, NULL, NULL, 0, 0, NULL, &st) == FFI_BAD_ARG, "submit(NULL)");
    gusset_status_free(&st);

    CHECK(gusset_take(NULL, 1, NULL, NULL, NULL, &st) == FFI_BAD_ARG, "take(NULL)");
    gusset_status_free(&st);

    CHECK(gusset_cancel(NULL, 1, &st) == FFI_BAD_ARG, "cancel(NULL)");
    gusset_status_free(&st);

    CHECK(gusset_cancel_all(NULL, &st) == FFI_BAD_ARG, "cancel_all(NULL)");
    gusset_status_free(&st);

    CHECK(gusset_handle_ring(NULL, NULL, NULL, NULL, NULL, &st) == FFI_BAD_ARG, "handle_ring(NULL)");
    gusset_status_free(&st);

    CHECK(gusset_buf_alloc(NULL, 64, NULL, NULL, &st) == FFI_BAD_ARG, "buf_alloc(NULL)");
    gusset_status_free(&st);

    CHECK(gusset_buf_free(NULL, 1, &st) == FFI_BAD_ARG, "buf_free(NULL)");
    gusset_status_free(&st);

    return 0;
}

static int check_full_handle_lifecycle(void) {
    CHECK(gusset_init() == FFI_OK, "gusset_init failed");

    int fds[2] = {-1, -1};
    CHECK(pipe(fds) == 0, "pipe() failed");

    GussetHandle *handle = NULL;
    FfiStatus st;
    memset(&st, 0, sizeof(st));

    /* Bad arguments on open. */
    CHECK(gusset_handle_open(GUSSET_MAX_POOL_SIZE + 1u, fds[1], &handle, &st) == FFI_BAD_ARG,
          "open over MAX_POOL_SIZE must return FFI_BAD_ARG");
    CHECK(handle == NULL, "failed open must leave handle NULL");
    gusset_status_free(&st);

    /* Valid open. */
    CHECK(gusset_handle_open(1, fds[1], &handle, &st) == FFI_OK, "gusset_handle_open failed");
    CHECK(handle != NULL, "handle must be non-NULL");
    gusset_status_free(&st);

    /* AllocStats before and after buffer allocation. */
    AllocStats stats_before;
    memset(&stats_before, 0, sizeof(stats_before));
    gusset_alloc_stats(&stats_before);

    /* Bad buffer lengths. */
    uint64_t buf_id = 0;
    uint8_t *buf_ptr = NULL;
    CHECK(gusset_buf_alloc(handle, 0, &buf_id, &buf_ptr, &st) == FFI_BAD_ARG,
          "buf_alloc(0) must return FFI_BAD_ARG");
    gusset_status_free(&st);

    /* Valid buffer allocation: verify 64-byte alignment. */
    CHECK(gusset_buf_alloc(handle, 128, &buf_id, &buf_ptr, &st) == FFI_OK,
          "gusset_buf_alloc(128) failed");
    CHECK(buf_id != 0 && buf_ptr != NULL, "valid buf_alloc must return id and ptr");
    CHECK(((uintptr_t)buf_ptr % 64u) == 0u, "buffer must be 64-byte aligned");
    gusset_status_free(&st);

    AllocStats stats_during;
    memset(&stats_during, 0, sizeof(stats_during));
    gusset_alloc_stats(&stats_during);
    CHECK(stats_during.live_bytes >= stats_before.live_bytes + 128u,
          "live_bytes must reflect allocated buffer");

    /* Write diagnostic echo payload (mode 0) into the Rust buffer. */
    buf_ptr[0] = 0u;
    buf_ptr[1] = 0xABu;
    buf_ptr[2] = 0xCDu;

    /* Submit with unknown flag bits -> FFI_BAD_ARG. */
    CallHeader bad_hdr;
    memset(&bad_hdr, 0, sizeof(bad_hdr));
    bad_hdr.flags = (1u << 31);
    uint64_t ticket = 0;
    CHECK(gusset_submit(handle, &bad_hdr, NULL, 0, buf_id, &ticket, &st) == FFI_BAD_ARG,
          "unknown flags must return FFI_BAD_ARG");
    gusset_status_free(&st);

    /* Valid submit using the Rust buffer. */
    CallHeader hdr;
    memset(&hdr, 0, sizeof(hdr));
    hdr.flags = GUSSET_FLAG_DIAGNOSTIC_ENGINE;
    CHECK(gusset_submit(handle, &hdr, NULL, 0, buf_id, &ticket, &st) == FFI_OK,
          "gusset_submit failed");
    CHECK(ticket != 0, "ticket must be non-zero");
    gusset_status_free(&st);

    /* Wait for completion ticket on the pipe. */
    uint64_t completed_ticket = 0;
    ssize_t n = read(fds[0], &completed_ticket, sizeof(completed_ticket));
    CHECK(n == (ssize_t)sizeof(completed_ticket), "failed to read completion ticket");
    CHECK(completed_ticket == ticket, "completed ticket mismatch");

    /* Take result and verify payload bytes. */
    uint64_t out_buf_id = 0;
    uint8_t *out_ptr = NULL;
    size_t out_len = 0;
    CHECK(gusset_take(handle, ticket, &out_buf_id, &out_ptr, &out_len, &st) == FFI_OK,
          "gusset_take failed");
    CHECK(out_len == 128u && out_ptr != NULL, "unexpected take output length");
    CHECK(out_ptr[1] == 0xABu && out_ptr[2] == 0xCDu, "echo payload mismatch");
    gusset_status_free(&st);

    uint64_t clean_out_id = out_buf_id & ~GUSSET_TAKE_OWNED_FLAG;
    if (clean_out_id != 0) {
        CHECK(gusset_buf_free(handle, clean_out_id, &st) == FFI_OK,
              "gusset_buf_free(out_buf) failed");
        gusset_status_free(&st);
    }
    CHECK(gusset_buf_free(handle, buf_id, &st) == FFI_OK, "gusset_buf_free(in_buf) failed");
    gusset_status_free(&st);

    /* Exercise cancel and cancel_all. */
    CHECK(gusset_cancel(handle, ticket, &st) == FFI_OK, "gusset_cancel failed");
    gusset_status_free(&st);
    CHECK(gusset_cancel_all(handle, &st) == FFI_OK, "gusset_cancel_all failed");
    gusset_status_free(&st);

    /* Attach completion ring and verify layout offsets and alignment. */
    const GussetRing *ring = NULL;
    const uint8_t *shared = NULL;
    const uint8_t *slots = NULL;
    uint64_t capacity = 0;
    CHECK(gusset_handle_ring(handle, &ring, &shared, &slots, &capacity, &st) == FFI_OK,
          "gusset_handle_ring failed");
    CHECK(ring != NULL && shared != NULL && slots != NULL && capacity >= 1u,
          "ring outputs must be populated");
    CHECK(((uintptr_t)shared % 8u) == 0u, "ring shared pointer alignment");
    CHECK(((uintptr_t)slots % 8u) == 0u, "ring slots pointer alignment");
    uint64_t shared_cap = 0;
    uint64_t slot_bytes = 0;
    memcpy(&shared_cap, shared + GUSSET_RING_OFF_CAPACITY, sizeof(shared_cap));
    memcpy(&slot_bytes, shared + GUSSET_RING_OFF_SLOT_BYTES, sizeof(slot_bytes));
    CHECK(shared_cap == capacity, "ring shared capacity mismatch");
    CHECK(slot_bytes == GUSSET_RING_SLOT_BYTES, "ring slot bytes mismatch");
    gusset_status_free(&st);

    /* Drain logs into a valid buffer. */
    uint8_t log_buf[1024];
    size_t log_written = 0;
    gusset_drain_logs(log_buf, sizeof(log_buf), &log_written);
    CHECK(log_written <= sizeof(log_buf), "drain_logs exceeded buffer length");

    /* Close handle, release ring, and close read end of pipe. */
    CHECK(gusset_handle_close(handle, &st) == FFI_OK, "gusset_handle_close failed");
    gusset_status_free(&st);
    gusset_ring_release(ring);
    close(fds[0]);

    /* Shutdown and re-arm via gusset_init. */
    CHECK(gusset_shutdown(1000u) == FFI_OK, "gusset_shutdown failed");
    CHECK(gusset_init() == FFI_OK, "gusset_init rearm failed");

    return 0;
}

static int plant_ub_negative_control(void) {
    /* Deliberate signed integer overflow to prove -fsanitize=undefined
     * -fno-sanitize-recover=all is active and halts execution. */
    volatile int x = INT_MAX;
    int y = x + 1;
    printf("UNEXPECTED: planted UB did not trap (y=%d)\n", y);
    return 0;
}

int main(int argc, char **argv) {
    if (argc > 1 && strcmp(argv[1], "--plant-ub") == 0) {
        return plant_ub_negative_control();
    }
    if (check_abi_layout_and_fields() != 0) {
        return 1;
    }
    if (check_null_and_enum_contracts() != 0) {
        return 1;
    }
    if (check_full_handle_lifecycle() != 0) {
        return 1;
    }
    printf("UBSan C-ABI boundary harness passed (all 17 exports verified)\n");
    return 0;
}
