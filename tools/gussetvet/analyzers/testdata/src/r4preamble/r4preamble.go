package r4preamble

/*
#include <stdlib.h>
static void drop_it(void* p) { free(p); }
static void fine(void* p) { (void)p; }
*/
import "C"

func Touch() {}
