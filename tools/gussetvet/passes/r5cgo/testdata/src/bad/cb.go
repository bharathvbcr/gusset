package bad

//export goCallback // want `R5: //export makes Go callable from C`
func goCallback() {}
