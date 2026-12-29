package main

import (
	"testing"
	"time"
)

const testBuffer = len(relayBuffer{})

// trace feeds reads into a pacer. Each one comes after the given time.
type trace struct {
	pacer
	now    time.Time
	oneCPU bool
}

func newTrace() *trace { return &trace{now: time.Unix(1000, 0)} }

func (t *trace) read(after time.Duration, n int) time.Duration {
	t.now = t.now.Add(after)
	t.readAt(n, testBuffer, t.now, t.oneCPU)
	return t.pause
}

func TestPacerNeverDelaysTheFirst64KiB(t *testing.T) {
	p := newTrace()
	for sent := 0; sent < bulkBytes; sent += 1 << 10 {
		if pause := p.read(time.Millisecond, 1<<10); pause != 0 {
			t.Fatalf("waits %v after %d bytes", pause, sent+1<<10)
		}
	}
	if pause := p.read(time.Millisecond, 1); pause != maxPause {
		t.Errorf("waits %v after 65,537 bytes", pause)
	}
}

func TestPacerForgetsATransferAfterAGap(t *testing.T) {
	for gap, want := range map[time.Duration]time.Duration{bulkGap: maxPause, bulkGap + 1: 0} {
		p := newTrace()
		for range 100 {
			p.read(time.Millisecond, 1<<10)
		}
		if pause := p.read(gap, 1<<10); pause != want {
			t.Errorf("waits %v after a gap of %v", pause, gap)
		}
	}
	// The gap itself does not make the next burst look slow.
	p := newTrace()
	p.read(0, 1<<10)
	p.read(time.Second, testBuffer)
	p.read(10*time.Microsecond, testBuffer)
	if pause := p.read(10*time.Microsecond, 7); pause != 0 {
		t.Errorf("waits %v inside a fast burst", pause)
	}
}

func TestPacerWaitsOnlyWhenTheSocketIsEmpty(t *testing.T) {
	const each = 500 * time.Microsecond
	p := newTrace()
	for range 8 {
		if pause := p.read(each, testBuffer); pause != 0 {
			t.Fatalf("waits %v although more is there", pause)
		}
	}
	if pause := p.read(each, testBuffer-1); pause == 0 {
		t.Error("does not wait after the socket is empty")
	}
}

func TestPacerWaitFollowsTheSpeed(t *testing.T) {
	for _, c := range []struct {
		mbit float64
		want time.Duration
	}{
		{1, maxPause}, {22, maxPause}, {65, maxPause}, {131.072, 2 * time.Millisecond}, {524.288, 500 * time.Microsecond}, {2000, 0},
	} {
		p := newTrace()
		n := 3000
		each := time.Duration(float64(n) * 8 / c.mbit * 1e3)
		var pause time.Duration
		for range 40 {
			pause = p.read(each, n)
		}
		if c.mbit == 1 { // 24 ms between two pieces: never bulk.
			c.want = 0
		}
		if diff := pause - c.want; diff < -10*time.Microsecond || diff > 10*time.Microsecond {
			t.Errorf("%v Mbit/s: waits %v, want %v", c.mbit, pause, c.want)
		}
	}
}

func TestPacerDoesNotWaitBetweenRareBigPieces(t *testing.T) {
	for _, c := range []struct {
		n    int
		each time.Duration
		want time.Duration
	}{
		{bigPiece, 6 * time.Millisecond, 0},
		{bigPiece, maxPause, maxPause}, // The wait itself collected this much.
		{bigPiece - 1, 6 * time.Millisecond, maxPause},
		{3000, 6 * time.Millisecond, maxPause}, // Perhaps the start of a burst.
	} {
		p := newTrace()
		var pause time.Duration
		for range 40 {
			pause = p.read(c.each, c.n)
		}
		if pause != c.want {
			t.Errorf("%d bytes every %v: waits %v, want %v", c.n, c.each, pause, c.want)
		}
	}
}

func TestPacerOnOneCPU(t *testing.T) {
	for _, c := range []struct {
		name string
		n    int
		each time.Duration
		want time.Duration
	}{
		{"fast in small pieces", 3000, 50 * time.Microsecond, maxPause},
		{"fast in big pieces", bigPiece, 200 * time.Microsecond, 0},
		{"medium, collected by the wait", 32 << 10, 3500 * time.Microsecond, 3500 * time.Microsecond},
		{"slow in small pieces", 3000, time.Millisecond, maxPause},
		{"slow in big pieces", bigPiece, 6 * time.Millisecond, 0},
	} {
		p := newTrace()
		p.oneCPU = true
		var pause time.Duration
		for range 40 {
			pause = p.read(c.each, c.n)
		}
		if pause != c.want {
			t.Errorf("%s: waits %v, want %v", c.name, pause, c.want)
		}
	}
}

// socket is a model of the way from Xray on several CPUs: a sender with a fixed speed that stops while the socket is full.
func socket(bytesPerSecond float64, holds int, run time.Duration) (moved, reads int) {
	p := newTrace()
	start := p.now
	waiting, credit := 0, 0.0
	pass := func(d time.Duration) {
		p.now = p.now.Add(d)
		credit += bytesPerSecond * d.Seconds()
		n := min(int(credit)/2900*2900, holds-waiting) // Network packets come in pairs.
		if waiting += n; waiting == holds {
			credit = 0 // The sender stood still.
		} else {
			credit -= float64(n)
		}
	}
	for p.now.Sub(start) < run {
		if p.pause > 0 {
			pass(max(0, p.last.Add(p.pause).Sub(p.now)))
		}
		for waiting == 0 {
			pass(20 * time.Microsecond)
		}
		n := min(waiting, testBuffer)
		waiting -= n
		moved, reads = moved+n, reads+1
		p.readAt(n, testBuffer, p.now, false)
		pass(10 * time.Microsecond) // Passing it on takes time.
	}
	return moved, reads
}

func TestPacerDoesNotLimitAFastTransfer(t *testing.T) {
	const speed = 600e6 // Bytes per second. A fixed wait of 4 ms allows about 45e6.
	moved, _ := socket(speed, 180<<10, time.Second)
	if float64(moved) < speed*0.8 {
		t.Errorf("only %.0f of %.0f MB/s", float64(moved)/1e6, speed/1e6)
	}
}

func TestPacerCollectsAMediumTransfer(t *testing.T) {
	const speed = 9e6 // 72 Mbit/s collects 36 KB in 4 ms.
	moved, reads := socket(speed, 180<<10, time.Second)
	if moved < speed*0.98 || moved/reads < batchBytes*8/10 {
		t.Errorf("%d bytes in %d reads, %d each", moved, reads, moved/reads)
	}
}
