package foundry

import (
	"runtime"
	"runtime/metrics"
)

// gcPace is how much the process may allocate, with no collection in between,
// before a conversion asks for one. One conversion of a dense text leaves up to
// 25 MiB behind, so this is not a bound on the garbage but on how much of it
// is left lying when the next conversion starts; at 32 MiB the worst upload
// measured 30 MiB more than at 16, for the same time.
const gcPace = 16 << 20

// gcPacer keeps the garbage of a conversion from piling up on top of what the
// import has to hold anyway.
//
// A conversion drops memory in large pieces: every asset the reader inflates
// replaces the last one (up to 32 MiB each), and the parse tree of a dense
// page is tens of megabytes that are garbage a moment later. The collector
// paces itself by the live heap, and during an import that is the upload plus
// the unpacked world — so it would let as much garbage again accumulate before
// it runs, which is exactly the headroom the web process does not have (see
// MaxUploadBytes). The pacer asks for a collection whenever gcPace bytes were
// allocated without one. In a small heap the collector runs far more often
// than that by itself and the pacer never acts; mark time is short either way,
// because nearly all an import holds is bytes without pointers.
type gcPacer struct {
	samples [2]metrics.Sample
	allocs  uint64
	cycles  uint64
	// forced counts the collections asked for, for the tests.
	forced int
}

func newGCPacer() *gcPacer {
	p := &gcPacer{}
	p.samples[0].Name = "/gc/heap/allocs:bytes"
	p.samples[1].Name = "/gc/cycles/total:gc-cycles"
	p.allocs, p.cycles = p.read()
	return p
}

func (p *gcPacer) read() (allocs, cycles uint64) {
	metrics.Read(p.samples[:])
	if p.samples[0].Value.Kind() != metrics.KindUint64 || p.samples[1].Value.Kind() != metrics.KindUint64 {
		return 0, 0 // a runtime without these metrics: the pacer never acts
	}
	return p.samples[0].Value.Uint64(), p.samples[1].Value.Uint64()
}

// tick is called after each step that drops a large piece of memory.
func (p *gcPacer) tick() {
	allocs, cycles := p.read()
	if cycles == p.cycles && allocs-p.allocs >= gcPace {
		runtime.GC()
		p.forced++
		allocs, cycles = p.read()
	}
	if cycles != p.cycles {
		p.allocs, p.cycles = allocs, cycles
	}
}
