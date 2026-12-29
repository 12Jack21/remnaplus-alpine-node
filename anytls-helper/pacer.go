package main

import "time"

const (
	bulkBytes  = 64 << 10
	bulkPause  = 4 * time.Millisecond
	bulkGap    = 20 * time.Millisecond
	fullEnough = 16 << 10
)

// pacer lets data collect during a bulk transfer. Over a real network a transfer arrives in many
// small pieces, and handling each piece on its own costs several times the CPU. Short exchanges
// are never delayed: a transfer counts as bulk after 64 KiB without a gap.
type pacer struct {
	busy  int
	last  time.Time
	pause bool
}

func (p *pacer) wait() {
	if p.pause {
		time.Sleep(bulkPause)
	}
}

// read notes that n bytes arrived in a buffer of the given size.
func (p *pacer) read(n, size int) {
	now := time.Now()
	if now.Sub(p.last) > bulkGap {
		p.busy = 0
	}
	p.last = now
	p.busy += n
	p.pause = p.busy > bulkBytes && n < size && n < fullEnough
}
