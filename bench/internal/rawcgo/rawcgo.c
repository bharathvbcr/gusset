#include <stdlib.h>
#include <stddef.h>

void* bench_raw_alloc(size_t n) {
    return calloc(1, n);
}

void bench_raw_free(void* p) {
    free(p);
}
