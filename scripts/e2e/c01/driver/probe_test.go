//go:build c01lab

package main

import (
	"os"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	f, err := os.CreateTemp("", "c01-effects-")
	if err != nil {
		panic(err)
	}
	journal = f
	code := m.Run()
	if err := journal.Close(); err != nil {
		code = 1
	}
	if err := os.Remove(journal.Name()); err != nil {
		code = 1
	}
	os.Exit(code)
}
func TestSideEffectsAreNotDeduplicated(t *testing.T) {
	for i := 0; i < 2; i++ {
		effect(44, 7, 3, 6, false)
	}
	raw, err := os.ReadFile(journal.Name())
	if err != nil || strings.Count(string(raw), "\t44\t7\t3\t6\n") != 2 {
		t.Fatal("lost duplicate evidence")
	}
}
