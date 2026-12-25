package main

import "testing"

func makeFifo(t *testing.T, _ string) {
	t.Helper()
	t.Skip("Windows has no named pipes in the filesystem")
}
