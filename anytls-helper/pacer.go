package main

import "time"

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

// pacer lets data collect during a bulk transfer. Over a real network a transfer arrives in many
// small pieces, and handling each piece on its own costs several times the CPU. Short exchanges
// are never delayed: a transfer counts as bulk after 64 KiB without a gap.
//
// The wait follows the speed of the transfer. A fixed one would limit it: the local socket to Xray
// holds about 180 KiB, so Xray would fill it early and then stand still until the wait is over.
// Big pieces that come less often than the longest wait need none: it would end before the next one.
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
func (p *pacer) read(n, size int) { p.readAt(n, size, time.Now()) }

func (p *pacer) readAt(n, size int, now time.Time) {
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
	took := now.Sub(p.empty)
	rareAndBig := n >= bigPiece && took > maxPause*5/4 // A timer can be late.
	if p.busy > bulkBytes && p.fresh > 0 && !rareAndBig {
		if p.pause = min(maxPause, time.Duration(float64(took)/float64(p.fresh)*batchBytes)); p.pause < minPause {
			p.pause = 0
		}
	}
	p.fresh, p.empty = 0, now
}
