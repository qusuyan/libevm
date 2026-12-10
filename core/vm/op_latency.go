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
	"errors"
	"math"
	"sync/atomic"
	_ "unsafe" // for go:linkname

	"github.com/ava-labs/libevm/common"
	"github.com/ava-labs/libevm/params"
)

// Per-instruction latency profiling.
//
// When enabled, [EVMInterpreter.Run] times every instruction it executes, and
// the profiler times the other work that a transaction does. Each sample
// belongs to a row, such as an (opcode, gas charged) pair; see [OpLatencyRow].
// Nothing is kept for the whole run: the samples of each transaction are
// tallied per row, from [EVM.BeginOpLatencyTx] to [OpLatencyTx.End], and handed
// to the caller; see [OpLatencyTxRows]. Samples taken outside a transaction
// so profiled are dropped.
//
// What a sample covers:
//   - Latency spans the whole instruction: stack validation, constant and
//     dynamic gas calculation (which performs the state reads for opcodes such
//     as SSTORE and CALL), memory expansion and the opcode's execute function.
//   - Latency is exclusive of nested call frames: the time the interpreter
//     spends running the callee's instructions is subtracted from the
//     CALL/CREATE-family instruction that started it. The call's own overhead
//     (account and code loading, snapshots, value transfer) stays attributed to
//     the calling instruction.
//   - Running a precompile and depositing a created contract's code are
//     recorded on their own, against the gas they consume, and are subtracted
//     from the instruction that called the precompile or created the contract;
//     see [OpLatencyPrecompileRow] and [OpLatencyCodeDepositRow]. A
//     stateful precompile can call back into the EVM. The call frames that its
//     calls run are recorded per instruction, and the precompiles that they
//     run as runs of those precompiles, so their time is not the calling
//     precompile's, and nor is any of the calls' gas. Making each call, such
//     as taking a snapshot and loading the callee's code, stays in the calling
//     precompile's time, as it does in a CALL instruction's. A precompile call
//     that ends out of gas, which burns all the gas supplied to it, is
//     recorded on its own in the same way.
//   - Gas is constant plus dynamic gas, excluding gas forwarded to a callee and
//     the stipend that a call transferring value adds to it, which are not
//     consumed by the instruction itself. All gas is counted as charged,
//     before any refund at the end of the transaction.
//   - Instructions that fail before executing (stack validation or out of gas)
//     are not recorded, except that a call- or create-family instruction that
//     cannot pay for itself is recorded on its own; see
//     [OpLatencyCallOutOfGasRow]. So is a creation that finds its address
//     taken, which burns the gas it was to give the new contract; see
//     [OpLatencyCreateCollisionRow].
//   - Gas burned in any other way is recorded nowhere. A call frame that fails
//     with an error other than a revert, such as running out of gas at any
//     other instruction, and a creation that fails after its init code has run,
//     because its code is too large or invalid or its deposit unaffordable,
//     burn all the gas they were given less what their recorded instructions
//     and work account for. A precompile that fails with an error other than
//     running out of gas or a revert burns the rest of the gas supplied to it.
//     A transaction whose own creation finds its address taken burns all the
//     gas it has left after its intrinsic gas. Nor is any gas recorded that
//     libevm's PreprocessingGasCharge and CanCreateContract hooks charge;
//     coreth's charge none.
//   - Every sample includes the cost of about one clock read, plus one more
//     for each interval cut out of it, such as a nested call frame or a
//     precompile call. Each tally subtracts their cost, as
//     [SetOpLatencyClockReadNanos] sets it; see [OpLatencyTxRowSample].
//   - Profiling must not be enabled or disabled while an EVM is running; see
//     [SetOpLatencyProfiling].

// nanotime is the runtime's monotonic clock. It is about half the cost of
// time.Now, which matters when it brackets every instruction.
//
//go:linkname nanotime runtime.nanotime
func nanotime() int64

// opLatencyFakeClock, if set, replaces the profiling clock with a counter that
// every read advances by one. Tests use it to make every sample an exact count
// of the clock reads it includes and of the work it covers, which they simulate
// by advancing the counter. The profiler's bookkeeping advances it by far more,
// so that a sample that includes any comes out wrong; see
// [opLatencyBookkeeping].
var opLatencyFakeClock *int64

// opLatencyNow reads the profiling clock. It is small enough to be inlined.
func opLatencyNow() int64 {
	if c := opLatencyFakeClock; c != nil {
		*c++
		return *c
	}
	return nanotime()
}

// opLatencyBookkeeping marks profiler work that no sample may include, such as
// recording a sample or telling how an instruction or a precompile call ended.
// Under the fake clock it advances the counter by opLatencyBookkeepingTicks, so
// that a sample that includes such work comes out too long by that much.
func opLatencyBookkeeping() {
	if c := opLatencyFakeClock; c != nil {
		*c += opLatencyBookkeepingTicks
	}
}

// opLatencyBookkeepingTicks is far more than the work that any sample in the
// tests covers, and few enough that the fake clock does not overflow.
const opLatencyBookkeepingTicks = 1 << 30

// opLatency is the profiler's global state.
var opLatency struct {
	enabled atomic.Bool
	// clockRead holds the bits of the float64 that
	// [SetOpLatencyClockReadNanos] set.
	clockRead atomic.Uint64
}

// SetOpLatencyClockReadNanos sets the cost in nanoseconds of one clock read,
// such as [OpLatencyClockOverhead] measures, which is subtracted from every
// sample once per clock read that it includes; see [OpLatencyTxRowSample].
// Set it before enabling profiling. It is zero until set.
func SetOpLatencyClockReadNanos(ns float64) {
	opLatency.clockRead.Store(math.Float64bits(ns))
}

// OpLatencyClockReadNanos returns the cost of a clock read that
// [SetOpLatencyClockReadNanos] set.
func OpLatencyClockReadNanos() float64 {
	return math.Float64frombits(opLatency.clockRead.Load())
}

// SetOpLatencyProfiling enables or disables per-instruction latency profiling
// for all interpreters in the process. Change it only while no EVM is running:
// a call or transaction that is running when it changes is profiled only in
// part, and its samples are wrong.
func SetOpLatencyProfiling(enabled bool) {
	opLatency.enabled.Store(enabled)
}

// OpLatencyProfilingEnabled reports whether per-instruction latency profiling
// is enabled.
func OpLatencyProfilingEnabled() bool {
	return opLatency.enabled.Load()
}

// Transaction-level latency profiling.
//
// The interpreter loop is not all of a transaction's execution. Applying a
// transaction also checks the sender's nonce and balance, buys gas, prepares
// the access list, loads the recipient and its code, transfers value, refunds
// gas and pays the fee, and a plain value transfer runs no instructions at all.
// That work is paid for by the transaction's intrinsic gas: the base cost plus
// the calldata, access list and contract creation costs. It is recorded per
// transaction against the intrinsic gas, less any that pays for work done
// outside the transaction (see [OpLatencyTx.End]), just as an instruction's
// latency is against the gas the instruction charged.
//
// Calling a precompile directly, and depositing the code of a contract that it
// creates, are charged as neither intrinsic gas nor instruction gas. They are
// recorded on their own, as when an instruction does them, and are not part of
// the transaction's sample.

// An OpLatencyTx times the part of one transaction's execution that falls
// outside the interpreter loop. Get one from [EVM.BeginOpLatencyTx] as soon as
// applying the transaction begins and call [OpLatencyTx.End] as soon as it
// ends, or [OpLatencyTx.Discard] if the transaction turned out not to be
// applied.
//
// All the time from [EVM.BeginOpLatencyTx] to the end of [OpLatencyTx.End] or
// [OpLatencyTx.Discard], the profiler's bookkeeping for the transaction
// included, is cut out of the sample of any [OpLatencyTask] under way.
type OpLatencyTx struct {
	in         *EVMInterpreter
	cut        int64  // when applying the transaction began
	start      int64  // when the transaction's own sample began
	rootNanos  int64  // in.opLatencyRootNanos when the transaction began
	rootReads  uint64 // in.opLatencyRootReads when the transaction began
	rootFrames uint64 // in.opLatencyRootFrames when the transaction began
}

// BeginOpLatencyTx starts profiling a transaction that is about to be applied
// with evm, and tallying its rows. Call it only while profiling is enabled, so
// that the transaction's interpreter frames are profiled and can be told apart
// from the time outside them; otherwise nothing is tallied.
//
// The transaction's sample starts here too unless [OpLatencyTx.Start] is
// called, to leave out of it work done in between that is not the
// transaction's, such as the profiler's own.
func (evm *EVM) BeginOpLatencyTx() OpLatencyTx {
	cut := opLatencyNow()
	in := evm.interpreter
	// Any tally not handed over, or handed over and not taken, is stale.
	in.opLatencyTxRows.Release()
	in.opLatencyDoneTxRows.Release()
	in.opLatencyTxRows, in.opLatencyDoneTxRows = nil, nil
	if opLatency.enabled.Load() {
		in.opLatencyTxRows = newOpLatencyTxRows()
	}
	return OpLatencyTx{
		in:         in,
		cut:        cut,
		start:      cut,
		rootNanos:  in.opLatencyRootNanos,
		rootReads:  in.opLatencyRootReads,
		rootFrames: in.opLatencyRootFrames,
	}
}

// Start starts the transaction's sample anew, leaving out of it everything
// since [EVM.BeginOpLatencyTx]. Nothing may run in the EVM in between.
func (t *OpLatencyTx) Start() {
	t.start = opLatencyNow()
}

// End records one transaction-level sample, keyed by the intrinsic gas the
// transaction was charged less untimedGas, and by whether the transaction ran
// any code, and ends the transaction's tally, which [EVM.TakeOpLatencyTxRows]
// then returns. The sample is the time elapsed since [EVM.BeginOpLatencyTx], or
// [OpLatencyTx.Start] if called, less the time spent in between in the
// top-level interpreter frames, precompile calls and code deposits, all of
// which are recorded on their own.
//
// untimedGas is the part of intrinsicGas that pays for work done outside the
// transaction's application, which the sample does not cover, such as verifying
// its predicates when the block is verified. The tally keeps it as
// [OpLatencyTxRows.UntimedGas].
//
// Like an instruction's, the sample includes measurement overhead: about one
// clock read, and one more for each top-level interpreter frame, precompile
// call and code deposit; see [OpLatencyTxRowSample].
func (t OpLatencyTx) End(intrinsicGas, untimedGas uint64) {
	elapsed := opLatencyNow() - t.start
	inside := t.in.opLatencyRootNanos - t.rootNanos
	reads := 1 + t.in.opLatencyRootReads - t.rootReads
	ranCode := t.in.opLatencyRootFrames != t.rootFrames
	untimedGas = min(untimedGas, intrinsicGas)
	if rows := t.in.opLatencyTxRows; rows != nil {
		rows.add(OpLatencyRow{Kind: OpLatencyTxRow, Flag: ranCode, Gas: intrinsicGas - untimedGas}, elapsed-inside, reads)
		rows.UntimedGas = untimedGas
		t.in.opLatencyDoneTxRows.Release()
		t.in.opLatencyDoneTxRows, t.in.opLatencyTxRows = rows, nil
	}
	t.Discard()
}

// Discard ends profiling a transaction without recording it, as for one that
// was not applied after all, and drops its tally. Its time is still cut out of
// any [OpLatencyTask] under way. [OpLatencyTx.End] calls it.
func (t OpLatencyTx) Discard() {
	opLatencyBookkeeping()
	// The tally of a transaction that End recorded was already handed over.
	t.in.opLatencyTxRows.Release()
	t.in.opLatencyTxRows = nil
	t.in.opLatencyAppliedTxs++
	// The time goes last, so that nothing but adding it up follows the clock
	// read.
	t.in.opLatencyAppliedNanos += opLatencyNow() - t.cut
}

// Parallel executors' task profiling.
//
// A parallel executor applies each transaction in a task of one of its
// workers, and does more besides: an execute task prepares the transaction's
// state and execution context, and a validate task checks what the
// transaction read and commits what it wrote. The executor's schedule prices
// that work at a constant per task, and its time is recorded per kind of task
// against that constant, the time spent applying transactions (see
// [OpLatencyTx]) excluded, with the rows of the transaction that the task was
// for.

// OpLatencyTaskKind identifies the kind of a parallel executor's task.
type OpLatencyTaskKind uint8

const (
	// OpLatencyExecuteTask executes a transaction.
	OpLatencyExecuteTask OpLatencyTaskKind = iota
	// OpLatencyValidateTask validates and commits a transaction's execution,
	// executing it again if it read stale state.
	OpLatencyValidateTask
)

// An OpLatencyTask times one task of a parallel executor's worker, less the
// time spent in it applying transactions, which is recorded on its own (see
// [OpLatencyTx]). Get one from [EVM.BeginOpLatencyTask], with the EVM that the
// worker applies transactions with, as soon as the task begins and call
// [OpLatencyTask.End] as soon as it ends. Work done in between that is not the
// task's, such as the executor's own timing of it, can be left out of the
// sample with [OpLatencyTask.Pause] and [OpLatencyTask.Resume].
//
// The zero OpLatencyTask does nothing, so that a task can be timed
// unconditionally while profiling is disabled.
type OpLatencyTask struct {
	in *EVMInterpreter
	// start is when the task began.
	start int64
	// paused is the total time paused, less, while paused, when the pause
	// began.
	paused int64
	pauses uint64
	// in.opLatencyAppliedNanos and in.opLatencyAppliedTxs when the task began.
	applied    int64
	appliedTxs uint64
}

// BeginOpLatencyTask starts timing a task of the worker that applies
// transactions with evm. Call it only while profiling is enabled.
func (evm *EVM) BeginOpLatencyTask() OpLatencyTask {
	opLatencyBookkeeping()
	in := evm.interpreter
	t := OpLatencyTask{in: in, applied: in.opLatencyAppliedNanos, appliedTxs: in.opLatencyAppliedTxs}
	t.start = opLatencyNow()
	return t
}

// Pause leaves what follows, up to [OpLatencyTask.Resume], out of the task's
// sample.
func (t *OpLatencyTask) Pause() {
	if t.in == nil {
		return
	}
	t.paused -= opLatencyNow()
	opLatencyBookkeeping()
	t.pauses++
}

// Resume ends a pause begun with [OpLatencyTask.Pause].
func (t *OpLatencyTask) Resume() {
	if t.in == nil {
		return
	}
	opLatencyBookkeeping()
	t.paused += opLatencyNow()
}

// End adds one sample of a task of the given kind to rows, the tally of the
// transaction that the task was for, if not nil, keyed by the gas that the
// task's own work is priced at, such as what the executor's schedule allots
// it; see [OpLatencyTxRows]. The sample is the time elapsed
// since [EVM.BeginOpLatencyTask] less the time paused and the time spent
// applying transactions.
//
// Like an instruction's, the sample includes measurement overhead: about one
// clock read, and one more for each pause and each transaction applied; see
// [OpLatencyTxRowSample].
func (t *OpLatencyTask) End(kind OpLatencyTaskKind, gas uint64, rows *OpLatencyTxRows) {
	if t.in == nil {
		return
	}
	end := opLatencyNow()
	applied := t.in.opLatencyAppliedNanos - t.applied
	nanos := end - t.start - t.paused - applied
	reads := 1 + t.pauses + t.in.opLatencyAppliedTxs - t.appliedTxs
	rows.add(OpLatencyRow{Kind: OpLatencyTaskRow, Task: kind, Gas: gas}, nanos, reads)
}

// Precompile and code deposit profiling.
//
// Running a precompile and depositing a created contract's code are paid for
// by gas of their own: the precompile's gas and 200 gas per byte of code. They
// can happen inside an instruction, from a CALL-family instruction or a
// CREATE-family one, or outside the interpreter loop, when a transaction calls
// a precompile or creates a contract. Either way they are recorded on their own
// and excluded from the instruction or transaction that did them. So are calls
// to a precompile that end out of gas, which burn all of the gas supplied,
// whether the precompile could not pay for itself, ran out while running, or
// returned the out-of-gas error of a call it made back into the EVM.

// An opLatencySide times work that is recorded on its own rather than as part
// of the instruction or transaction that does it: a precompile call or a code
// deposit. Four clock reads bound it:
//
//	if in.opLatencySideOn() {
//		s := in.beginOpLatencySide(opLatencyNow()) // the first read; the second ends beginOpLatencySide
//		// ... the work ...
//		s.recordPrecompile(opLatencyNow(), ...)    // the third read
//		s.exclude()                                // the fourth read
//	}
//
// The work's sample spans the second and third reads, and the time from the
// first to the fourth is cut out of the sample of whatever made the work. The
// rest of what the profiler does for the work, such as saving and restoring
// the accumulated times of whatever made it and recording the work's sample, falls
// between the first two reads or the last two, and so in neither sample. Little
// else falls in the sample of whatever made the work: the check of whether to
// time it, saving registers for the first read and, after the fourth, adding
// up the time and returning.
type opLatencySide struct {
	in         *EVMInterpreter
	cut        int64  // when the work began to be cut out of whatever made it
	start      int64  // when the work itself began
	inFrame    bool   // whether a profiled interpreter frame was running when the work began
	outer      int64  // in.opLatencyChildNanos if inFrame, else in.opLatencyRootNanos, when the work began
	outerReads uint64 // in.opLatencyChildReads if inFrame, else in.opLatencyRootReads, when the work began
	outerGas   uint64 // in.opLatencyNestedGas when the work began
}

// opLatencySideOn reports whether work done now is to be timed on its own:
// whether a profiled frame is running or, outside one, profiling is enabled.
// It is small enough to be inlined, as it is in the sample of whatever makes
// the work.
func (in *EVMInterpreter) opLatencySideOn() bool {
	return in.opLatencyFrame || opLatency.enabled.Load()
}

// beginOpLatencySide starts timing work to be recorded on its own, once
// [EVMInterpreter.opLatencySideOn] has reported that it is to be. cut is a
// clock read that the caller takes immediately before, from which on the work
// is cut out of whatever made it. The work's own sample starts at the clock
// read that beginOpLatencySide takes last.
func (in *EVMInterpreter) beginOpLatencySide(cut int64) opLatencySide {
	opLatencyBookkeeping()
	s := opLatencySide{in: in, cut: cut, inFrame: in.opLatencyFrame}
	if s.inFrame {
		// A stateful precompile can call back into the EVM. Collect the time of
		// the frames and precompile runs nested in the work, as an instruction
		// does.
		s.outer, in.opLatencyChildNanos = in.opLatencyChildNanos, 0
		s.outerReads, in.opLatencyChildReads = in.opLatencyChildReads, 0
	} else {
		// Outside the loop, the frames nested in the work are top-level
		// frames, and the precompile runs nested in it add to the same totals.
		s.outer, s.outerReads = in.opLatencyRootNanos, in.opLatencyRootReads
	}
	// Collect the gas of the calls that the work makes back into the EVM.
	s.outerGas, in.opLatencyNestedGas = in.opLatencyNestedGas, 0
	s.start = opLatencyNow()
	return s
}

// latency returns the time from the start of the work to end, a clock read
// taken as soon as the work was done, less the time of the call frames and
// precompile runs nested in it, which are recorded on their own, and the number
// of clock reads that the time includes.
func (s opLatencySide) latency(end int64) (int64, uint64) {
	nested, nestedReads := s.in.opLatencyChildNanos, s.in.opLatencyChildReads
	if !s.inFrame {
		nested, nestedReads = s.in.opLatencyRootNanos-s.outer, s.in.opLatencyRootReads-s.outerReads
	}
	return end - s.start - nested, 1 + nestedReads
}

// exclude ends cutting the work, including what is nested in it and the
// recording of its sample, out of the sample of whatever made it: an
// instruction, a precompile run or, failing both, the transaction. Call it
// last: nothing but adding up the time follows its clock read.
func (s opLatencySide) exclude() {
	opLatencyBookkeeping()
	// Whatever called back into the EVM to reach the work accounts for its gas
	// along with that of the rest of the call.
	s.in.opLatencyNestedGas = s.outerGas
	// Cutting the work out leaves one more clock read in the sample it is cut
	// from.
	if s.inFrame {
		s.in.opLatencyChildReads = s.outerReads + 1
		s.in.opLatencyChildNanos = s.outer + opLatencyNow() - s.cut
	} else {
		s.in.opLatencyRootReads = s.outerReads + 1
		s.in.opLatencyRootNanos = s.outer + opLatencyNow() - s.cut
	}
}

// opLatencyCalledBack records that a stateful precompile consumed gas by
// calling back into the EVM: the gas of the call, which the rows of the
// instructions, precompile runs and other work within it account for, but for
// any that a failing call burns, which is recorded nowhere.
func (in *EVMInterpreter) opLatencyCalledBack(gas uint64) {
	in.opLatencyNestedGas += gas
}

// recordPrecompile records a call to the precompile at addr that ended at end,
// a clock read taken as soon as the precompile returned, having been supplied
// with gas, reported remaining gas as left and returned err. Like the time of
// the frames and precompile runs that its calls back into the EVM ran, their
// gas is not recorded as its own; nor is the rest of the gas of those calls.
func (s opLatencySide) recordPrecompile(end int64, addr common.Address, supplied, remaining uint64, err error) {
	opLatencyBookkeeping()
	nanos, reads := s.latency(end)
	// A call that runs out of gas, whether the precompile could not pay for
	// itself, ran out while running or passed on the out-of-gas error of a call
	// it made back into the EVM, burns all the gas supplied to it, however much
	// the precompile reported as left.
	gas, outOfGas := supplied-remaining, errors.Is(err, ErrOutOfGas)
	if outOfGas {
		gas = supplied
	}
	gas -= min(gas, s.in.opLatencyNestedGas)
	s.in.opLatencyTxRows.add(OpLatencyRow{Kind: OpLatencyPrecompileRow, Flag: outOfGas, Addr: addr, Gas: gas}, nanos, reads)
}

// recordCodeDeposit records a code deposit that ended at end, a clock read
// taken as soon as the code was stored, and consumed gas.
func (s opLatencySide) recordCodeDeposit(end int64, gas uint64) {
	nanos, reads := s.latency(end)
	s.in.opLatencyTxRows.add(OpLatencyRow{Kind: OpLatencyCodeDepositRow, Gas: gas}, nanos, reads)
}

// Calls and creations that cannot pay for themselves.
//
// A call- or create-family instruction that runs out of gas before it
// executes, while paying for itself, never calls or creates anything, and its
// frame fails, burning all the gas that the frame had left. It is recorded on
// its own, against that gas, and not with the instructions that executed.

// opLatencyCallOutOfGas reports whether the instruction op, which ended its
// frame with err, is a call- or create-family instruction that could not pay
// for itself: it ran out of gas, or would have needed more than can be
// counted. Executing one never fails with either error, so only paying for it
// can.
func opLatencyCallOutOfGas(op OpCode, err error) bool {
	opLatencyBookkeeping()
	switch op {
	case CALL, CALLCODE, DELEGATECALL, STATICCALL, CREATE, CREATE2:
		return errors.Is(err, ErrOutOfGas) || errors.Is(err, ErrGasUintOverflow)
	}
	return false
}

// Creations that find their address taken.
//
// A CREATE or CREATE2 whose new contract's address already has a nonce or code
// creates nothing and burns all the gas it was to give the new contract,
// although its frame carries on. It is recorded on its own, against that gas
// plus its own, and not with the instructions that created a contract.

// opLatencyCollided records that the creation being made found its address
// taken and burned gas, so that the instruction making it is recorded on its
// own. A transaction's own creation, which no instruction makes, is not
// recorded.
func (in *EVMInterpreter) opLatencyCollided(gas uint64) {
	if in.opLatencyFrame {
		in.opLatencyCollision, in.opLatencyCollisionGas = true, gas
	}
}

// opLatencyStipend returns the stipend that op, about to execute with stack,
// adds to the gas it forwards to its callee: that of a CALL or CALLCODE that
// transfers value, unless a CALL is in a read-only context, where it fails
// first; see opCall and opCallCode. The caller pays for the stipend as part of
// the value transfer, but gets back whatever the callee does not use.
func opLatencyStipend(op OpCode, stack *Stack, readOnly bool) uint64 {
	if (op == CALL && !readOnly || op == CALLCODE) && !stack.Back(2).IsZero() {
		return params.CallStipend
	}
	return 0
}

// OpLatencyClockOverhead measures the cost in nanoseconds of one read of the
// clock used for profiling. Every measured latency includes about this much
// measurement overhead per clock read it includes, which dominates the
// cheapest opcodes; pass it to [SetOpLatencyClockReadNanos] to have it
// subtracted from every sample. The overhead adds little to a row's standard
// deviation beyond the clock's own jitter, except in rows whose samples
// include different numbers of reads.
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
	for begin := opLatencyNow(); opLatencyNow()-begin < budget; {
		start := opLatencyNow()
		for i := 0; i < batch; i++ {
			opLatencyNow()
		}
		best = min(best, float64(opLatencyNow()-start)/(batch+1))
	}
	return best
}
