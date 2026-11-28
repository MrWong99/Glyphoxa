package fvtt

import (
	"errors"
	"fmt"
	"runtime"
	"runtime/metrics"
)

// gcPace is how much the process may allocate, with no collection in
// between, before the reader asks for one.
const gcPace = 16 << 20

// gcPacer keeps the garbage of a Read from piling up on top of what the
// import has to hold anyway.
//
// A Read drops memory in large pieces: an inflated document of megabytes is
// garbage once it is decoded, a parsed YAML document is two hundred times
// its text, a database directory goes when its last document was read. The
// collector paces itself by the live heap, and during an import that is the
// upload — tens of megabytes — so it would let as much garbage again
// accumulate before it runs, which is the headroom the web process does not
// have. The pacer asks for a collection whenever gcPace bytes were allocated
// without one. In a small heap the collector runs far more often than that
// by itself and the pacer never acts; mark time is short either way, because
// nearly all an import holds is bytes without pointers.
//
// The converter in the parent package has one like it for its own garbage;
// this package cannot import that one.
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

// pollEvery is how many bytes of work the reader does between two looks at
// its context and its pacer; stepCost is what one step counts for besides
// its bytes, so that a million empty lines are polled like a megabyte. At
// the reader's slowest (some 300 ns per byte, in YAML) pollEvery bytes are
// 20 ms.
const (
	pollEvery = 64 << 10
	stepCost  = 64
)

// poll looks at the context and lets the pacer act. Once the context has
// ended, it and every later call return the same error, which wraps the
// context's.
func (r *reader) poll() error {
	r.unpolled = 0
	if r.halt != nil {
		return r.halt
	}
	if err := r.ctx.Err(); err != nil {
		r.halt = fmt.Errorf("fvtt: read stopped: %w", err)
		return r.halt
	}
	r.pacer.tick()
	return nil
}

// step records n bytes of work done and polls when enough has gathered. It
// is what every loop of the reader calls, so that no stretch of a Read runs
// longer than one document without the context being consulted.
func (r *reader) step(n int) error {
	if r.unpolled += int64(n) + stepCost; r.unpolled < pollEvery {
		return r.halt
	}
	return r.poll()
}

// fatal reports the errors that end a Read: the upload is too large, or the
// context has ended. Any other error concerns one file, which is ignored.
func (r *reader) fatal(err error) bool {
	return err != nil && (errors.Is(err, ErrTooLarge) || (r.halt != nil && errors.Is(err, r.halt)))
}
