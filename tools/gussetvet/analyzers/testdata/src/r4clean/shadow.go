package r4clean

type fakeC struct {
	free    func()
	realloc func()
}

func ShadowedC() {
	C := fakeC{free: func() {}, realloc: func() {}}
	C.free()
	C.realloc()
}
