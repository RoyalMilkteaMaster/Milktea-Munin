package main

import (
	"strings"
	"syscall"
	"unsafe"
)

// unlockTerminal 開放偽終端機的另一端，回傳它的路徑。
func unlockTerminal(control func(request uintptr, value unsafe.Pointer)) string {
	var path [128]byte
	control(syscall.TIOCPTYGRANT, nil)
	control(syscall.TIOCPTYUNLK, nil)
	control(syscall.TIOCPTYGNAME, unsafe.Pointer(&path[0]))
	name, _, _ := strings.Cut(string(path[:]), "\x00")
	return name
}
