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
	"sort"
	"sync"

	"github.com/ava-labs/libevm/common"
)

// Per-transaction rows.
//
// The profiler keeps nothing for the whole run. For every transaction, it
// tallies the samples of each row that the transaction recorded: their number,
// total time, total clock reads and sum of squared times. Every statistic of a
// row over a run, and how rows run together in a transaction and how their
// times vary together, can be computed from the tallies.
//
// A transaction's tally starts at [EVM.BeginOpLatencyTx] and ends at
// [OpLatencyTx.End], after which [EVM.TakeOpLatencyTxRows] returns it. It
// covers every sample recorded in between with that EVM: instructions, calls
// out of gas, creations finding their address taken, precompile runs, code
// deposits and the transaction's own sample. [OpLatencyTask.End] adds a
// parallel executor task's sample to the tally of the transaction that the
// task was for. Tallying is bookkeeping, done outside every sample.

// OpLatencyRowKind identifies what kind of work an [OpLatencyRow] is.
type OpLatencyRowKind uint8

const (
	// OpLatencyInstructionRow is an instruction, keyed by the constant plus
	// dynamic gas it charged, less any gas it forwarded to a callee and the
	// stipend that a call transferring value adds to it.
	OpLatencyInstructionRow OpLatencyRowKind = iota
	// OpLatencyCallOutOfGasRow is a call- or create-family instruction that
	// could not pay for itself, keyed by all the gas that its frame had left
	// when it began, which the failure burned. Its latency is that of finding
	// out.
	OpLatencyCallOutOfGasRow
	// OpLatencyCreateCollisionRow is a CREATE or CREATE2 that found its
	// address taken, keyed by the gas it was charged plus the gas it burned.
	OpLatencyCreateCollisionRow
	// OpLatencyPrecompileRow is a precompile call, keyed by its address, by
	// whether it ran out of gas and by the gas it consumed or, if it ran out,
	// was supplied with, less that of any calls it made back into the EVM. Its
	// latency excludes the frames and precompile runs of those calls, though
	// not the making of them.
	OpLatencyPrecompileRow
	// OpLatencyCodeDepositRow is a created contract's code deposit, keyed by
	// its gas: 200 per byte of code.
	OpLatencyCodeDepositRow
	// OpLatencyTxRow is a transaction's time outside the interpreter loop,
	// keyed by its intrinsic gas less any for work done outside it and by
	// whether it ran any code: whether it called an account with code, created
	// a contract with init code, or called a precompile that called back into
	// an account with code; see [OpLatencyTx.End].
	OpLatencyTxRow
	// OpLatencyTaskRow is a parallel executor's task, keyed by its kind and
	// the gas its own work is priced at; see [OpLatencyTask].
	OpLatencyTaskRow
)

// An OpLatencyRow identifies the row that a sample belongs to. Only the fields
// that the kind of row is keyed by are set.
type OpLatencyRow struct {
	Kind OpLatencyRowKind
	// Op is the opcode of an instruction, call out of gas or collision row.
	Op OpCode
	// Task is the kind of a task row.
	Task OpLatencyTaskKind
	// Flag is whether a precompile row's calls ran out of gas, and whether a
	// transaction row's transactions ran code.
	Flag bool
	// Addr is the address of a precompile row's precompile.
	Addr common.Address
	// Gas is the gas that the row's samples are keyed by, as described for
	// the row's kind; see [OpLatencyRowKind].
	Gas uint64
}

// OpLatencyTxRowSample sums the samples of one row that a transaction
// recorded.
type OpLatencyTxRowSample struct {
	Row   OpLatencyRow
	Count uint64
	// Nanos is the total latency, net of measurement: each sample as measured,
	// at least zero, less the cost of the clock reads it includes (see
	// [SetOpLatencyClockReadNanos]). A sample includes one, plus one for each
	// interval cut out of it, such as a nested call frame, a precompile call or
	// a code deposit. A cheap sample can come out negative.
	Nanos float64
	// SumSq is the sum of the squares of the samples' latencies, as counted in
	// Nanos.
	SumSq float64
	// Reads is the clock reads that the samples included, which Nanos is net
	// of. It is kept to check the profiler's accounting.
	Reads uint64
}

// OpLatencyTxRows is the tally of the rows that one transaction recorded, in
// the order it first recorded them. Release it once done with it.
type OpLatencyTxRows struct {
	Samples []OpLatencyTxRowSample
	// UntimedGas is the transaction's intrinsic gas that pays for work done
	// outside it, which its row leaves out; see [OpLatencyTx.End].
	UntimedGas uint64

	index map[OpLatencyRow]int32
	// last caches, per opcode, the sample of the instruction row last
	// recorded, valid while its gen is the tally's: most opcodes only ever
	// charge a single gas amount, so this avoids nearly all map lookups.
	last [256]struct {
		gas uint64
		idx int32
		gen uint32
	}
	gen uint32
}

var opLatencyTxRowsPool = sync.Pool{
	New: func() any {
		return &OpLatencyTxRows{index: make(map[OpLatencyRow]int32)}
	},
}

func newOpLatencyTxRows() *OpLatencyTxRows {
	r := opLatencyTxRowsPool.Get().(*OpLatencyTxRows)
	r.Samples = r.Samples[:0]
	r.UntimedGas = 0
	clear(r.index)
	// The cache entries of earlier transactions, and the zero entries of a new
	// tally, are of other generations.
	r.gen++
	if r.gen == 0 {
		clear(r.last[:])
		r.gen = 1
	}
	return r
}

// Release returns the tally for reuse. It must not be used afterwards.
func (r *OpLatencyTxRows) Release() {
	if r != nil {
		opLatencyTxRowsPool.Put(r)
	}
}

// sample returns the index of row's sample, adding one if need be.
func (r *OpLatencyTxRows) sample(row OpLatencyRow) int32 {
	i, ok := r.index[row]
	if !ok {
		i = int32(len(r.Samples))
		r.Samples = append(r.Samples, OpLatencyTxRowSample{Row: row})
		r.index[row] = i
	}
	return i
}

func (s *OpLatencyTxRowSample) add(nanos int64, reads uint64) {
	n := float64(max(nanos, 0)) - OpLatencyClockReadNanos()*float64(reads)
	s.Count++
	s.Nanos += n
	s.Reads += reads
	s.SumSq += n * n
}

// add tallies a sample of row. A nil tally tallies nothing.
func (r *OpLatencyTxRows) add(row OpLatencyRow, nanos int64, reads uint64) {
	if s := opLatencyTestSink; s != nil {
		s.add(row, nanos, reads)
	}
	if r == nil {
		return
	}
	opLatencyBookkeeping()
	r.Samples[r.sample(row)].add(nanos, reads)
}

// addInstruction is add for an instruction row.
func (r *OpLatencyTxRows) addInstruction(op OpCode, gas uint64, nanos int64, reads uint64) {
	if s := opLatencyTestSink; s != nil {
		s.add(OpLatencyRow{Kind: OpLatencyInstructionRow, Op: op, Gas: gas}, nanos, reads)
	}
	if r == nil {
		return
	}
	opLatencyBookkeeping()
	e := &r.last[op]
	if e.gen != r.gen || e.gas != gas {
		e.gas, e.idx, e.gen = gas, r.sample(OpLatencyRow{Kind: OpLatencyInstructionRow, Op: op, Gas: gas}), r.gen
	}
	r.Samples[e.idx].add(nanos, reads)
}

// TakeOpLatencyTxRows returns the tally of the last transaction profiled with
// evm, if [OpLatencyTx.End] recorded it, and forgets it. It returns nil if the
// transaction was discarded, profiling was disabled, or the tally was already
// taken: [EVM.BeginOpLatencyTx] drops a tally not taken by then.
func (evm *EVM) TakeOpLatencyTxRows() *OpLatencyTxRows {
	in := evm.interpreter
	r := in.opLatencyDoneTxRows
	in.opLatencyDoneTxRows = nil
	return r
}

// opLatencyTestSink, if set, also tallies every sample that the profiler
// takes, whether or not a transaction is being profiled, from every EVM. Tests
// use it to see all the samples of a row together. It is nil otherwise.
var opLatencyTestSink *opLatencySink

type opLatencySink struct {
	mu   sync.Mutex
	rows *OpLatencyTxRows
}

func (s *opLatencySink) add(row OpLatencyRow, nanos int64, reads uint64) {
	opLatencyBookkeeping()
	s.mu.Lock()
	s.rows.Samples[s.rows.sample(row)].add(nanos, reads)
	s.mu.Unlock()
}

// OpLatencyBlockTx is the tally of one transaction of a block; see
// [CollectOpLatencyTxRows].
type OpLatencyBlockTx struct {
	Block uint64
	Index int
	Rows  *OpLatencyTxRows
}

var opLatencyCollected struct {
	mu  sync.Mutex
	txs []OpLatencyBlockTx
}

// CollectOpLatencyTxRows keeps the tally of the transaction at index in block
// until [TakeCollectedOpLatencyTxRows] takes it. A nil tally is not kept.
func CollectOpLatencyTxRows(block uint64, index int, rows *OpLatencyTxRows) {
	if rows == nil {
		return
	}
	opLatencyBookkeeping()
	opLatencyCollected.mu.Lock()
	opLatencyCollected.txs = append(opLatencyCollected.txs, OpLatencyBlockTx{block, index, rows})
	opLatencyCollected.mu.Unlock()
}

// ResetOpLatencyTxRows releases every tally kept by [CollectOpLatencyTxRows]
// and not yet taken.
func ResetOpLatencyTxRows() {
	for _, tx := range TakeCollectedOpLatencyTxRows() {
		tx.Rows.Release()
	}
}

// TakeCollectedOpLatencyTxRows returns every tally kept by
// [CollectOpLatencyTxRows] since the last call, ordered by block and index,
// and forgets them. Release each tally once done with it.
func TakeCollectedOpLatencyTxRows() []OpLatencyBlockTx {
	opLatencyCollected.mu.Lock()
	txs := opLatencyCollected.txs
	opLatencyCollected.txs = nil
	opLatencyCollected.mu.Unlock()
	sort.Slice(txs, func(i, j int) bool {
		if txs[i].Block != txs[j].Block {
			return txs[i].Block < txs[j].Block
		}
		return txs[i].Index < txs[j].Index
	})
	return txs
}
