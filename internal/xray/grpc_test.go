package xray

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestReadiness(t *testing.T) {
	// The former fixed interval confirmed a 35ms startup only at 2s.
	for _, tc := range []struct {
		name                      string
		readyMS, wantMS, attempts int
	}{
		{"already running", 0, 0, 1},
		{"small", 19, 20, 2},
		{"normal", 35, 60, 3},
		{"large", 159, 300, 5},
		{"slow", 3200, 4300, 7},
		{"never", 21000, 20000, 14},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := &processState{done: make(chan struct{})}
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				start := time.Now()
				attempts := 0
				ok := waitForGRPC(ctx, p, func(context.Context) bool {
					attempts++
					return time.Since(start) >= time.Duration(tc.readyMS)*time.Millisecond
				})
				if ok != (tc.readyMS <= tc.wantMS) || time.Since(start) != time.Duration(tc.wantMS)*time.Millisecond || attempts != tc.attempts {
					t.Fatalf("ready=%v elapsed=%v attempts=%d", ok, time.Since(start), attempts)
				}
			})
		})
	}
}

func TestReadinessInterrupted(t *testing.T) {
	for _, tc := range []struct {
		name       string
		exit, hang bool
	}{
		{"cancel during delay", false, false},
		{"cancel during RPC", false, true},
		{"exit during delay", true, false},
		{"exit during RPC", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := &processState{done: make(chan struct{})}
				ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
				defer cancel()
				start := time.Now()
				time.AfterFunc(time.Millisecond, func() {
					if tc.exit {
						p.markExited(nil)
						close(p.done)
					} else {
						cancel()
					}
				})
				ok := waitForGRPC(ctx, p, func(ctx context.Context) bool {
					if tc.hang {
						<-ctx.Done()
						return true // A late response cannot confirm a cancelled start.
					}
					return false
				})
				if ok || time.Since(start) != time.Millisecond {
					t.Fatalf("ready=%v elapsed=%v", ok, time.Since(start))
				}
			})
		})
	}
}
