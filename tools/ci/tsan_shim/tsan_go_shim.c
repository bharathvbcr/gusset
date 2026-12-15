/*
 * C11 compatibility shim for linking a Rust `-Zsanitizer=thread` staticlib
 * (`libgusset.a`) into a `go test -race` binary without `//go:linkname`,
 * `asmcgocall`, or Go runtime patches (R13).
 *
 * Go's `runtime/race` syso (`race_linux.syso`) is compiled in `TSAN_GO` mode:
 *   - Its `__tsan_init(thr, proc, cb)` and `__tsan_func_exit(thr)` signatures
 *     collide with LLVM C/Rust TSan's 0-argument `__tsan_init()` and
 *     `__tsan_func_exit()`. The workflow redefines those two references in
 *     `target/gusset/libgusset.a` to `__rust_tsan_init` and
 *     `__rust_tsan_func_exit` with `objcopy --redefine-sym`.
 *   - It does not export the LLVM C/Rust TSan instrumentation hooks
 *     (`__tsan_read{1..16}`, `__tsan_write{1..16}`, `__tsan_atomic*`,
 *     `__tsan_func_entry`, `__tsan_memcpy/memmove/memset`).
 *   - Go's `racecalladdr<>` only tracks Go heap/data addresses and skips
 *     Rust-owned allocations. Full Rust-side TSan race detection runs in the
 *     dedicated `tsan` job against LLVM's `libtsan`.
 *
 * This shim implements all LLVM TSan atomic hooks using C11 `__atomic_*`
 * builtins, memory intrinsics using libc `memcpy`/`memmove`/`memset`, and
 * resolves the remaining instrumentation hooks so `go test -race` links and
 * executes the TSan-instrumented `libgusset.a` cleanly.
 */

#include <stddef.h>
#include <stdint.h>
#include <string.h>

static inline int to_c11_mo(int mo) {
    switch (mo) {
    case 0:
        return __ATOMIC_RELAXED;
    case 1:
        return __ATOMIC_CONSUME;
    case 2:
        return __ATOMIC_ACQUIRE;
    case 3:
        return __ATOMIC_RELEASE;
    case 4:
        return __ATOMIC_ACQ_REL;
    default:
        return __ATOMIC_SEQ_CST;
    }
}

static inline int to_c11_fail_mo(int mo) {
    switch (mo) {
    case 0:
        return __ATOMIC_RELAXED;
    case 1:
        return __ATOMIC_CONSUME;
    case 2:
        return __ATOMIC_ACQUIRE;
    case 3:
        return __ATOMIC_RELAXED;
    case 4:
        return __ATOMIC_ACQUIRE;
    default:
        return __ATOMIC_SEQ_CST;
    }
}

void __rust_tsan_init(void) {}
void __tsan_func_entry(void *pc) { (void)pc; }
void __rust_tsan_func_exit(void) {}

void __tsan_read1(void *addr) { (void)addr; }
void __tsan_read2(void *addr) { (void)addr; }
void __tsan_read4(void *addr) { (void)addr; }
void __tsan_read8(void *addr) { (void)addr; }
void __tsan_read16(void *addr) { (void)addr; }

void __tsan_write1(void *addr) { (void)addr; }
void __tsan_write2(void *addr) { (void)addr; }
void __tsan_write4(void *addr) { (void)addr; }
void __tsan_write8(void *addr) { (void)addr; }
void __tsan_write16(void *addr) { (void)addr; }

void __tsan_unaligned_read2(void *addr) { (void)addr; }
void __tsan_unaligned_read4(void *addr) { (void)addr; }
void __tsan_unaligned_read8(void *addr) { (void)addr; }
void __tsan_unaligned_read16(void *addr) { (void)addr; }

void __tsan_unaligned_write2(void *addr) { (void)addr; }
void __tsan_unaligned_write4(void *addr) { (void)addr; }
void __tsan_unaligned_write8(void *addr) { (void)addr; }
void __tsan_unaligned_write16(void *addr) { (void)addr; }

void *__tsan_memcpy(void *dst, const void *src, size_t n) {
    return memcpy(dst, src, n);
}
void *__tsan_memmove(void *dst, const void *src, size_t n) {
    return memmove(dst, src, n);
}
void *__tsan_memset(void *dst, int c, size_t n) {
    return memset(dst, c, n);
}

void __tsan_atomic_thread_fence(int mo) {
    __atomic_thread_fence(to_c11_mo(mo));
}
void __tsan_atomic_signal_fence(int mo) {
    __atomic_signal_fence(to_c11_mo(mo));
}

#define DEFINE_TSAN_ATOMICS(BITS, TYPE)                                                                \
    TYPE __tsan_atomic##BITS##_load(const volatile TYPE *a, int mo) {                                  \
        return __atomic_load_n(a, to_c11_mo(mo));                                                      \
    }                                                                                                  \
    void __tsan_atomic##BITS##_store(volatile TYPE *a, TYPE v, int mo) {                               \
        __atomic_store_n(a, v, to_c11_mo(mo));                                                         \
    }                                                                                                  \
    TYPE __tsan_atomic##BITS##_exchange(volatile TYPE *a, TYPE v, int mo) {                            \
        return __atomic_exchange_n(a, v, to_c11_mo(mo));                                               \
    }                                                                                                  \
    TYPE __tsan_atomic##BITS##_fetch_add(volatile TYPE *a, TYPE v, int mo) {                           \
        return __atomic_fetch_add(a, v, to_c11_mo(mo));                                                \
    }                                                                                                  \
    TYPE __tsan_atomic##BITS##_fetch_sub(volatile TYPE *a, TYPE v, int mo) {                           \
        return __atomic_fetch_sub(a, v, to_c11_mo(mo));                                                \
    }                                                                                                  \
    TYPE __tsan_atomic##BITS##_fetch_and(volatile TYPE *a, TYPE v, int mo) {                           \
        return __atomic_fetch_and(a, v, to_c11_mo(mo));                                                \
    }                                                                                                  \
    TYPE __tsan_atomic##BITS##_fetch_or(volatile TYPE *a, TYPE v, int mo) {                            \
        return __atomic_fetch_or(a, v, to_c11_mo(mo));                                                 \
    }                                                                                                  \
    TYPE __tsan_atomic##BITS##_fetch_xor(volatile TYPE *a, TYPE v, int mo) {                           \
        return __atomic_fetch_xor(a, v, to_c11_mo(mo));                                                \
    }                                                                                                  \
    TYPE __tsan_atomic##BITS##_fetch_nand(volatile TYPE *a, TYPE v, int mo) {                          \
        return __atomic_fetch_nand(a, v, to_c11_mo(mo));                                               \
    }                                                                                                  \
    TYPE __tsan_atomic##BITS##_compare_exchange_val(volatile TYPE *a, TYPE c, TYPE v, int mo,          \
                                                    int fmo) {                                         \
        TYPE expected = c;                                                                             \
        __atomic_compare_exchange_n(a, &expected, v, 0, to_c11_mo(mo), to_c11_fail_mo(fmo));           \
        return expected;                                                                               \
    }                                                                                                  \
    int __tsan_atomic##BITS##_compare_exchange_strong(volatile TYPE *a, TYPE *c, TYPE v, int mo,       \
                                                      int fmo) {                                       \
        return __atomic_compare_exchange_n(a, c, v, 0, to_c11_mo(mo), to_c11_fail_mo(fmo));            \
    }                                                                                                  \
    int __tsan_atomic##BITS##_compare_exchange_weak(volatile TYPE *a, TYPE *c, TYPE v, int mo,         \
                                                    int fmo) {                                         \
        return __atomic_compare_exchange_n(a, c, v, 1, to_c11_mo(mo), to_c11_fail_mo(fmo));            \
    }

DEFINE_TSAN_ATOMICS(8, int8_t)
DEFINE_TSAN_ATOMICS(16, int16_t)
DEFINE_TSAN_ATOMICS(32, int32_t)
DEFINE_TSAN_ATOMICS(64, int64_t)
