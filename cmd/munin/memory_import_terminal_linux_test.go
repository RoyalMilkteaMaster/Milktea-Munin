package main

import (
	"fmt"
	"syscall"
	"unsafe"
)

// unlockTerminal 開放偽終端機的另一端，回傳它的路徑。
func unlockTerminal(control func(request uintptr, value unsafe.Pointer)) string {
	var number, unlocked int32
	control(syscall.TIOCGPTN, unsafe.Pointer(&number))
	control(syscall.TIOCSPTLCK, unsafe.Pointer(&unlocked))
	return fmt.Sprintf("/dev/pts/%d", number)
}
