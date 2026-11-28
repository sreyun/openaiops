//go:build windows

package main

import "testing"

// r1-1: enumerating monitors on every frame must not create a new Windows
// callback each time (the runtime aborts after 2000 of them).
func TestMonitorsDoesNotExhaustCallbacks(t *testing.T) {
	c := &winCapture{}
	for i := 0; i < 2500; i++ {
		if len(c.Monitors()) == 0 {
			t.Fatal("no monitor reported")
		}
	}
}
