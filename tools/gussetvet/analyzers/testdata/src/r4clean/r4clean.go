package r4clean

/*
#include <stdlib.h>
typedef struct { int free; int realloc; } Holder;
extern void gusset_buf_free(void *p);
extern void gusset_status_free(void *p);
static int clean(Holder *h, void *p) {
	// free(p) and realloc(p, 1) in a comment
	gusset_buf_free(p);
	gusset_status_free(p);
	return h->free + h->realloc;
}
*/
import "C"

func Clean() {
	var h C.Holder
	_ = C.clean(&h, nil)
}
