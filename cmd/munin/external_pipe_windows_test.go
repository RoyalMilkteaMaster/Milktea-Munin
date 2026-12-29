package main

import "testing"

const hasPipes = false

func makePipe(t *testing.T, path string) (stop func() (waited bool)) {
	t.Skip("沒有具名管道的檔案")
	return nil
}
