package main

import (
	"fmt"
	"io"
)

// release-build 會寫入這兩個值，自行建置的執行檔維持 dev。
var (
	version      = "dev"
	updateSource = ""
)

func init() {
	commands["version"] = command{"顯示版本", func(_ []string, stdout, _ io.Writer) int {
		fmt.Fprintln(stdout, version)
		return exitOK
	}}
}
