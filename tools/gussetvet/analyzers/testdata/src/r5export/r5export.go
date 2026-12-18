package r5export

//export badCallback // want "R5: //export makes Go callable from C"
func badCallback() {}
