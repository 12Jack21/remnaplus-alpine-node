package main

import (
	"runtime"
	"time"
)

const (
	bulkBytes = 64 << 10
	bulkGap   = 20 * time.Millisecond
	// One wait should collect this much. It is less than a buffer holds, so the next read empties
	// the socket again.
	batchBytes = 32 << 10
	maxPause   = 4 * time.Millisecond
	minPause   = 250 * time.Microsecond // A shorter sleep costs more than it saves.
	bigPiece   = 16 << 10
)

// oneCPU means that Xray and the helper take turns. A CPU limit on a larger machine does not count:
// they still run at the same time there.
var oneCPU = runtime.NumCPU() == 1

// pacer lets data collect during a bulk transfer. Over a real network a transfer arrives in many
// small pieces, and handling each piece on its own costs several times the CPU. A transfer counts
// as bulk after 64 KiB without a gap, so short exchanges are not delayed. Only one that shares its
// session with a bulk upload can be, by the longest wait.
//
// The wait follows the speed of the transfer. A fixed one would limit it: the local socket to Xray
// holds about 180 KiB, so Xray would fill it early and then stand still until the wait is over.
// Big pieces that come less often than the longest wait need none: it would end before the next one.
//
// On one CPU a fast transfer catches up in big pieces after any wait. There the longest wait hardly
// limits it, and it also lets Xray work in bigger pieces.
type pacer struct {
	busy  int       // Bytes since the last gap.
	last  time.Time // The last read.
	fresh int       // Bytes since a read last emptied the socket,
	empty time.Time // and when that was.
	pause time.Duration
}

// wait counts from the last read, because data also collects while that is passed on.
func (p *pacer) wait() {
	if p.pause > 0 {
		time.Sleep(time.Until(p.last.Add(p.pause)))
	}
}

// read notes that n bytes arrived in a buffer of the given size.
func (p *pacer) read(n, size int) { p.readAt(n, size, time.Now(), oneCPU) }

func (p *pacer) readAt(n, size int, now time.Time, oneCPU bool) {
	if now.Sub(p.last) > bulkGap {
		p.busy, p.fresh, p.empty = 0, 0, now
	}
	p.last = now
	p.busy += n
	p.fresh += n
	p.pause = 0
	if n == size {
		return // More is already there.
	}
	took, fresh := now.Sub(p.empty), p.fresh
	p.fresh, p.empty = 0, now
	if p.busy <= bulkBytes || fresh == 0 {
		return
	}
	pause := min(maxPause, time.Duration(float64(took)/float64(fresh)*batchBytes))
	if oneCPU && pause < maxPause/2 {
		pause = maxPause
		if n >= bigPiece {
			pause = 0
		}
	}
	rare := took > maxPause*5/4 // A timer can be late.
	if pause >= minPause && !(rare && n >= bigPiece) {
		p.pause = pause
	}
}
