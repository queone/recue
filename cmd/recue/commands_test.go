package main

import (
	"testing"
	"time"
)

//gavel:serial it sets RECUE_TEST_CALL_TIMEOUT in this process
func TestNothingLengthensTheCallLimit(t *testing.T) {
	for v, want := range map[string]time.Duration{"": callTimeout, "1s": time.Second, "1h": callTimeout,
		"-1s": callTimeout, "x": callTimeout} {
		t.Setenv("RECUE_TEST_CALL_TIMEOUT", v)
		if got := callLimit(); got != want {
			t.Errorf("%q: %s, want %s", v, got, want)
		}
	}
}
