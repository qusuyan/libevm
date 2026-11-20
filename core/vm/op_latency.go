// Copyright 2026 the libevm authors.
//
// The libevm additions to go-ethereum are free software: you can redistribute
// them and/or modify them under the terms of the GNU Lesser General Public License
// as published by the Free Software Foundation, either version 3 of the License,
// or (at your option) any later version.
//
// The libevm additions are distributed in the hope that they will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the GNU Lesser
// General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see
// <http://www.gnu.org/licenses/>.

package vm

import (
	"math"
	"math/big"
	"math/bits"
	"sort"
	"sync"
	"sync/atomic"
	_ "unsafe" // for go:linkname
)

// Per-instruction latency profiling.
//
// When enabled, [EVMInterpreter.Run] times every instruction it executes and
// folds the measurement into a running summary keyed by (opcode, gas charged).
// Only the count, sum and sum of squares of the latencies are kept, so memory
// is bounded by the number of distinct keys and not by the length of the trace.
//
// What a sample covers:
//   - Latency spans the whole instruction: stack validation, constant and
//     dynamic gas calculation (which performs the state reads for opcodes such
//     as SSTORE and CALL), memory expansion and the opcode's execute function.
//   - Latency is exclusive of nested call frames: the time the interpreter
//     spends running the callee's instructions is subtracted from the
//     CALL/CREATE-family instruction that started it. The call's own overhead
//     (account and code loading, snapshots, value transfer, precompiles) stays
//     attributed to the calling instruction.
//   - Gas is constant plus dynamic gas, excluding gas forwarded to a callee,
//     which is not consumed by the instruction itself.
//   - Instructions that fail before executing (stack validation or out of gas)
//     are not recorded.
//   - Every sample includes the cost of roughly one clock read; see
//     [OpLatencyClockOverhead].

// nanotime is the runtime's monotonic clock. It is about half the cost of
// time.Now, which matters when it brackets every instruction.
//
//go:linkname nanotime runtime.nanotime
func nanotime() int64

type opLatencyKey struct {
	op  OpCode
	gas uint64
}

// opLatencyMoments are the exact integer moments of a set of latencies in
// nanoseconds. They are cheap to update, exact, and can be merged by addition.
type opLatencyMoments struct {
	count uint64
	sum   uint64
	// 128-bit sum of squares.
	sumSqHi, sumSqLo uint64
}

func (m *opLatencyMoments) add(nanos uint64) {
	m.count++
	m.sum += nanos
	hi, lo := bits.Mul64(nanos, nanos)
	var carry uint64
	m.sumSqLo, carry = bits.Add64(m.sumSqLo, lo, 0)
	m.sumSqHi += hi + carry
}

func (m *opLatencyMoments) merge(o *opLatencyMoments) {
	m.count += o.count
	m.sum += o.sum
	var carry uint64
	m.sumSqLo, carry = bits.Add64(m.sumSqLo, o.sumSqLo, 0)
	m.sumSqHi += o.sumSqHi + carry
}

// mean returns the arithmetic mean in nanoseconds.
func (m *opLatencyMoments) mean() float64 {
	if m.count == 0 {
		return 0
	}
	return float64(m.sum) / float64(m.count)
}

// variance returns the unbiased sample variance in nanoseconds squared,
// (n*sumSq - sum^2) / (n*(n-1)), computed exactly before rounding.
func (m *opLatencyMoments) variance() float64 {
	if m.count < 2 {
		return 0
	}
	n := new(big.Int).SetUint64(m.count)
	sum := new(big.Int).SetUint64(m.sum)
	sumSq := new(big.Int).SetUint64(m.sumSqHi)
	sumSq.Lsh(sumSq, 64).Add(sumSq, new(big.Int).SetUint64(m.sumSqLo))

	num := sumSq.Mul(sumSq, n)
	num.Sub(num, sum.Mul(sum, sum))
	den := n.Mul(n, new(big.Int).SetUint64(m.count-1))
	v, _ := new(big.Rat).SetFrac(num, den).Float64()
	return v
}

// An opLatencyCollector accumulates the samples of one interpreter at a time,
// so that recording a sample needs no synchronisation.
type opLatencyCollector struct {
	// mu is held by the owning interpreter for the duration of a top-level run,
	// and by readers while they merge the collector into a snapshot.
	mu    sync.Mutex
	stats map[opLatencyKey]*opLatencyMoments
	// last caches the most recent entry per opcode. Most opcodes only ever
	// charge a single gas amount, so this avoids nearly all map lookups.
	last [256]struct {
		gas     uint64
		moments *opLatencyMoments
	}
}

func (c *opLatencyCollector) record(op OpCode, gas uint64, nanos int64) {
	if nanos < 0 {
		nanos = 0
	}
	e := &c.last[op]
	m := e.moments
	if m == nil || e.gas != gas {
		k := opLatencyKey{op, gas}
		if m = c.stats[k]; m == nil {
			m = new(opLatencyMoments)
			c.stats[k] = m
		}
		e.gas, e.moments = gas, m
	}
	m.add(uint64(nanos))
}

func (c *opLatencyCollector) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.stats)
	clear(c.last[:])
}

var opLatency struct {
	enabled atomic.Bool

	mu sync.Mutex
	// all holds every collector ever created; free holds those not currently
	// owned by a running interpreter. The number of collectors is bounded by
	// the peak number of concurrently running top-level EVM calls.
	all, free []*opLatencyCollector
}

// SetOpLatencyProfiling enables or disables per-instruction latency profiling
// for all interpreters in the process. A change applies to top-level calls
// that start after it; calls already in flight keep their current setting.
func SetOpLatencyProfiling(enabled bool) {
	opLatency.enabled.Store(enabled)
}

// OpLatencyProfilingEnabled reports whether per-instruction latency profiling
// is enabled.
func OpLatencyProfilingEnabled() bool {
	return opLatency.enabled.Load()
}

func acquireOpLatencyCollector() *opLatencyCollector {
	opLatency.mu.Lock()
	var c *opLatencyCollector
	if n := len(opLatency.free); n > 0 {
		c = opLatency.free[n-1]
		opLatency.free = opLatency.free[:n-1]
	} else {
		c = &opLatencyCollector{stats: make(map[opLatencyKey]*opLatencyMoments)}
		opLatency.all = append(opLatency.all, c)
	}
	opLatency.mu.Unlock()

	c.mu.Lock()
	return c
}

func releaseOpLatencyCollector(c *opLatencyCollector) {
	c.mu.Unlock()

	opLatency.mu.Lock()
	opLatency.free = append(opLatency.free, c)
	opLatency.mu.Unlock()
}

// OpLatencyStat summarises the latency of every recorded execution of one
// opcode at one gas cost.
type OpLatencyStat struct {
	Op OpCode
	// Gas is the constant plus dynamic gas charged for the instruction,
	// excluding any gas forwarded to a callee.
	Gas uint64
	// Count is the number of executions summarised.
	Count uint64
	// Mean is the average latency in nanoseconds.
	Mean float64
	// StdDev is the sample standard deviation of the latency in nanoseconds:
	// the square root of the unbiased sample variance. It is zero when Count
	// is 1.
	StdDev float64
}

// OpLatencyStats returns the latency summary recorded so far, ordered by
// opcode and then gas. It is safe to call while EVMs are running, in which case
// transactions still in flight are included once they complete.
func OpLatencyStats() []OpLatencyStat {
	merged := make(map[opLatencyKey]*opLatencyMoments)

	opLatency.mu.Lock()
	for _, c := range opLatency.all {
		c.mu.Lock()
		for k, m := range c.stats {
			if dst := merged[k]; dst != nil {
				dst.merge(m)
			} else {
				cp := *m
				merged[k] = &cp
			}
		}
		c.mu.Unlock()
	}
	opLatency.mu.Unlock()

	out := make([]OpLatencyStat, 0, len(merged))
	for k, m := range merged {
		out = append(out, OpLatencyStat{
			Op:     k.op,
			Gas:    k.gas,
			Count:  m.count,
			Mean:   m.mean(),
			StdDev: math.Sqrt(m.variance()),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Op != out[j].Op {
			return out[i].Op < out[j].Op
		}
		return out[i].Gas < out[j].Gas
	})
	return out
}

// ResetOpLatencyStats discards everything recorded so far.
func ResetOpLatencyStats() {
	opLatency.mu.Lock()
	defer opLatency.mu.Unlock()
	for _, c := range opLatency.all {
		c.reset()
	}
}

// OpLatencyClockOverhead measures the cost in nanoseconds of one read of the
// clock used for profiling. Every recorded latency includes approximately this
// much measurement overhead, which dominates the cheapest opcodes; subtract it
// from the reported means to estimate the true cost. It does not affect the
// standard deviation beyond the clock's own jitter.
//
// The measurement takes about 100ms. It reports the fastest of many batches of
// reads, because a single short burst on a core that has been idle is several
// times slower than the reads made from a busy interpreter loop.
func OpLatencyClockOverhead() float64 {
	const (
		batch  = 1 << 12
		budget = 100_000_000 // nanoseconds
	)
	best := math.MaxFloat64
	for begin := nanotime(); nanotime()-begin < budget; {
		start := nanotime()
		for i := 0; i < batch; i++ {
			nanotime()
		}
		best = min(best, float64(nanotime()-start)/(batch+1))
	}
	return best
}
