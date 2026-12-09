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
	"fmt"
	"math"
	"math/big"
	"sync"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/ava-labs/libevm/common"
	"github.com/ava-labs/libevm/core/rawdb"
	"github.com/ava-labs/libevm/core/state"
	"github.com/ava-labs/libevm/core/types"
	"github.com/ava-labs/libevm/crypto"
	"github.com/ava-labs/libevm/libevm"
	"github.com/ava-labs/libevm/libevm/hookstest"
	"github.com/ava-labs/libevm/params"
)

func TestOpLatencyMoments(t *testing.T) {
	t.Run("matches direct computation", func(t *testing.T) {
		samples := []uint64{2, 4, 4, 4, 5, 5, 7, 9}
		var m opLatencyMoments
		for i, s := range samples {
			m.add(s, uint64(1+i%2))
		}
		require.Equal(t, uint64(len(samples)), m.count)
		require.InDelta(t, 5.0, m.mean(), 1e-12)
		require.InDelta(t, 1.5, m.meanReads(), 0)
		// Sum of squared deviations from the mean is 32, over n-1 = 7.
		require.InDelta(t, 32.0/7.0, m.variance(), 1e-12)
	})

	t.Run("fewer than two samples", func(t *testing.T) {
		var m opLatencyMoments
		require.Zero(t, m.mean())
		require.Zero(t, m.variance())
		require.Zero(t, m.meanReads())
		m.add(42, 1)
		require.InDelta(t, 42.0, m.mean(), 0)
		require.Zero(t, m.variance())
	})

	t.Run("small variance around a huge mean", func(t *testing.T) {
		// Floating-point sums of squares lose all precision here; the exact
		// integer moments must not. Squares also overflow 64 bits.
		const base = uint64(1) << 40
		var m opLatencyMoments
		for i := 0; i < 1_000_000; i++ {
			m.add(base+uint64(i%2), 1)
		}
		require.NotZero(t, m.sumSqHi, "sum of squares should need more than 64 bits")
		require.InDelta(t, float64(base)+0.5, m.mean(), 1e-3)
		// Half the samples are 0.5 below the mean and half 0.5 above.
		n := 1_000_000.0
		require.InDelta(t, 0.25*n/(n-1), m.variance(), 1e-9)
	})

	t.Run("merge equals adding to one", func(t *testing.T) {
		var a, b, all opLatencyMoments
		for i := uint64(0); i < 1000; i++ {
			v, reads := i*i*1_000_003, 1+i%4
			all.add(v, reads)
			if i%3 == 0 {
				a.add(v, reads)
			} else {
				b.add(v, reads)
			}
		}
		a.merge(&b)
		require.Equal(t, all, a)
	})
}

// opLatencyTestSetup enables profiling on empty statistics and restores the
// disabled, empty state when the test ends.
func opLatencyTestSetup(t *testing.T) {
	t.Helper()
	ResetOpLatencyStats()
	SetOpLatencyProfiling(true)
	t.Cleanup(func() {
		SetOpLatencyProfiling(false)
		ResetOpLatencyStats()
	})
}

func opLatencyStatsByKey(t *testing.T) map[opLatencyKey]OpLatencyStat {
	t.Helper()
	byKey := make(map[opLatencyKey]OpLatencyStat)
	for _, s := range OpLatencyStats() {
		k := opLatencyKey{s.Op, s.Gas}
		require.NotContainsf(t, byKey, k, "duplicate entry for %v at gas %d", s.Op, s.Gas)
		byKey[k] = s
	}
	return byKey
}

// Addresses and code for a caller that makes a single CALL to a callee that
// spins in a loop for opLatencyLoopIters iterations.
const opLatencyLoopIters = 20_000

var (
	opLatencyCallee = common.BytesToAddress([]byte("callee"))
	opLatencyCaller = common.BytesToAddress([]byte("caller"))

	// CALL charges different gas, and so is recorded under a different key,
	// depending on whether the callee is already in the access list.
	opLatencyColdCall = opLatencyKey{CALL, params.ColdAccountAccessCostEIP2929}
	opLatencyWarmCall = opLatencyKey{CALL, params.WarmStorageReadCostEIP2929}

	opLatencyCalleeCode = []byte{
		byte(PUSH2), byte(opLatencyLoopIters >> 8), byte(opLatencyLoopIters & 0xff),
		byte(JUMPDEST), // pc 3
		byte(PUSH1), 1,
		byte(SWAP1),
		byte(SUB),
		byte(DUP1),
		byte(PUSH1), 3,
		byte(JUMPI),
		byte(STOP),
	}
	opLatencyCallerCode = opLatencyCallCode(opLatencyCallee)
)

// opLatencyCallCode returns code that makes a single CALL to target, with all
// the gas it can forward.
func opLatencyCallCode(target common.Address) []byte {
	return append(append([]byte{
		byte(PUSH1), 0, // return size
		byte(PUSH1), 0, // return offset
		byte(PUSH1), 0, // input size
		byte(PUSH1), 0, // input offset
		byte(PUSH1), 0, // value
		byte(PUSH20),
	}, target.Bytes()...),
		byte(GAS),
		byte(CALL),
		byte(POP),
		byte(STOP),
	)
}

func newOpLatencyTestEVM(t *testing.T) *EVM {
	t.Helper()
	statedb, err := state.New(types.EmptyRootHash, state.NewDatabase(rawdb.NewMemoryDatabase()), nil)
	require.NoError(t, err)
	for addr, code := range map[common.Address][]byte{
		opLatencyCallee: opLatencyCalleeCode,
		opLatencyCaller: opLatencyCallerCode,
	} {
		statedb.CreateAccount(addr)
		statedb.SetCode(addr, code)
	}
	statedb.Finalise(true)

	vmctx := BlockContext{
		// Without a block number the EVM falls back to Frontier rules.
		BlockNumber: big.NewInt(1),
		Transfer:    func(StateDB, common.Address, common.Address, *uint256.Int) {},
		CanTransfer: func(StateDB, common.Address, *uint256.Int) bool { return true },
	}
	return NewEVM(vmctx, TxContext{}, statedb, params.AllEthashProtocolChanges, Config{})
}

func callOpLatencyCaller(t *testing.T, evm *EVM) {
	t.Helper()
	_, _, err := evm.Call(AccountRef(common.Address{}), opLatencyCaller, nil, 10_000_000, new(uint256.Int))
	require.NoError(t, err)
}

func TestOpLatencyProfiling(t *testing.T) {
	opLatencyTestSetup(t)

	const txs = 3
	evm := newOpLatencyTestEVM(t)
	for i := 0; i < txs; i++ {
		callOpLatencyCaller(t, evm)
	}
	require.Nil(t, evm.interpreter.opLatency, "collector must be released after the top-level call")

	stats := opLatencyStatsByKey(t)
	wantCounts := map[opLatencyKey]uint64{
		{PUSH1, GasFastestStep}:  txs * (5 + 2*opLatencyLoopIters),
		{PUSH2, GasFastestStep}:  txs,
		{PUSH20, GasFastestStep}: txs,
		{GAS, GasQuickStep}:      txs,
		{POP, GasQuickStep}:      txs,
		{STOP, 0}:                txs * 2,
		{JUMPDEST, 1}:            txs * opLatencyLoopIters,
		{SWAP1, GasFastestStep}:  txs * opLatencyLoopIters,
		{SUB, GasFastestStep}:    txs * opLatencyLoopIters,
		{DUP1, GasFastestStep}:   txs * opLatencyLoopIters,
		{JUMPI, GasSlowStep}:     txs * opLatencyLoopIters,
		// Gas forwarded to the callee must not be part of the key. The access
		// list is never reset between calls, so the callee is only cold once.
		opLatencyColdCall: 1,
		opLatencyWarmCall: txs - 1,
	}
	gotCounts := make(map[opLatencyKey]uint64)
	for k, s := range stats {
		gotCounts[k] = s.Count
	}
	require.Equal(t, wantCounts, gotCounts)

	for k, s := range stats {
		require.Greaterf(t, s.Mean, 0.0, "mean of %v", k.op)
		require.GreaterOrEqualf(t, s.StdDev, 0.0, "standard deviation of %v", k.op)
		require.Falsef(t, math.IsNaN(s.StdDev) || math.IsInf(s.StdDev, 0), "standard deviation of %v", k.op)
	}

	// The CALL's latency must exclude the time spent running the callee, which
	// executes ~100k instructions.
	var calleeNanos float64
	for _, op := range []OpCode{JUMPDEST, SWAP1, SUB, DUP1, JUMPI} {
		for k, s := range stats {
			if k.op == op {
				calleeNanos += s.Mean * float64(s.Count)
			}
		}
	}
	cold, warm := stats[opLatencyColdCall], stats[opLatencyWarmCall]
	callNanos := cold.Mean*float64(cold.Count) + warm.Mean*float64(warm.Count)
	require.Less(t, callNanos, calleeNanos/2, "CALL latency should be exclusive of the callee's instructions")

	t.Run("sorted by op then gas", func(t *testing.T) {
		all := OpLatencyStats()
		for i := 1; i < len(all); i++ {
			prev, cur := all[i-1], all[i]
			require.True(t, prev.Op < cur.Op || (prev.Op == cur.Op && prev.Gas < cur.Gas))
		}
	})

	t.Run("reset", func(t *testing.T) {
		ResetOpLatencyStats()
		require.Empty(t, OpLatencyStats())
		callOpLatencyCaller(t, evm)
		require.Equal(t, uint64(1), opLatencyStatsByKey(t)[opLatencyWarmCall].Count)
	})
}

func TestOpLatencyProfilingDisabled(t *testing.T) {
	ResetOpLatencyStats()
	require.False(t, OpLatencyProfilingEnabled())
	callOpLatencyCaller(t, newOpLatencyTestEVM(t))
	require.Empty(t, OpLatencyStats())
}

func TestOpLatencyProfilingConcurrent(t *testing.T) {
	opLatencyTestSetup(t)

	const (
		workers      = 8
		txsPerWorker = 4
	)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		evm := newOpLatencyTestEVM(t)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < txsPerWorker; j++ {
				if _, _, err := evm.Call(AccountRef(common.Address{}), opLatencyCaller, nil, 10_000_000, new(uint256.Int)); err != nil {
					t.Error(err)
				}
				// Reading concurrently with running EVMs must be safe.
				OpLatencyStats()
			}
		}()
	}
	wg.Wait()

	stats := opLatencyStatsByKey(t)
	const txs = workers * txsPerWorker
	require.Equal(t, uint64(workers), stats[opLatencyColdCall].Count)
	require.Equal(t, uint64(txs-workers), stats[opLatencyWarmCall].Count)
	require.Equal(t, uint64(txs*opLatencyLoopIters), stats[opLatencyKey{JUMPI, GasSlowStep}].Count)

	opLatency.mu.Lock()
	defer opLatency.mu.Unlock()
	require.LessOrEqual(t, len(opLatency.all), workers+1, "collectors should be reused across top-level calls")
	require.Len(t, opLatency.free, len(opLatency.all), "all collectors should be released")
}

func TestOpLatencyClockOverhead(t *testing.T) {
	overhead := OpLatencyClockOverhead()
	require.Greater(t, overhead, 0.0)
	require.Less(t, overhead, 1e6, "a clock read should take far less than a millisecond")
}

// spinOpLatency busy-waits for at least d nanoseconds or, under a fake clock,
// advances it by d.
func spinOpLatency(d int64) {
	if c := opLatencyFakeClock; c != nil {
		*c += d
		return
	}
	for start := nanotime(); nanotime()-start < d; {
	}
}

// useOpLatencyFakeClock replaces the profiling clock, for the rest of the test,
// with one that advances by one nanosecond per read, by whatever
// spinOpLatency simulates and, at every piece of the profiler's bookkeeping,
// by opLatencyBookkeepingTicks. Every sample is then exactly the number of
// clock reads that it includes plus the simulated work that it covers, unless
// it includes bookkeeping.
func useOpLatencyFakeClock(t *testing.T) {
	t.Helper()
	opLatencyFakeClock = new(int64)
	t.Cleanup(func() { opLatencyFakeClock = nil })
}

func opLatencyTxStatsByKey(t *testing.T) map[opLatencyTxKey]OpLatencyTxStat {
	t.Helper()
	byKey := make(map[opLatencyTxKey]OpLatencyTxStat)
	for _, s := range OpLatencyTxStats() {
		k := opLatencyTxKey{s.IntrinsicGas, s.RanCode}
		require.NotContainsf(t, byKey, k, "duplicate entry for intrinsic gas %d, ran code %t", s.IntrinsicGas, s.RanCode)
		byKey[k] = s
	}
	return byKey
}

// opLatencyInstructionNanos returns the total latency recorded per instruction.
func opLatencyInstructionNanos() float64 {
	var total float64
	for _, s := range OpLatencyStats() {
		total += s.Mean * float64(s.Count)
	}
	return total
}

func TestOpLatencyTx(t *testing.T) {
	const spin = 1_000_000 // nanoseconds spent outside the interpreter

	t.Run("excludes the interpreter loop", func(t *testing.T) {
		opLatencyTestSetup(t)
		evm := newOpLatencyTestEVM(t)

		before := nanotime()
		tx := evm.BeginOpLatencyTx()
		spinOpLatency(spin)
		callOpLatencyCaller(t, evm)
		tx.End(21_000, 0)
		elapsed := float64(nanotime() - before)

		stats := opLatencyTxStatsByKey(t)
		require.Len(t, stats, 1)
		got, ok := stats[opLatencyTxKey{21_000, true}]
		require.True(t, ok, "the transaction ran code")
		require.Equal(t, uint64(1), got.Count)
		require.Zero(t, got.StdDev)
		require.GreaterOrEqual(t, got.Mean, float64(spin), "time spent outside the interpreter must be included")

		// The instructions run in disjoint parts of the top-level frame, which
		// is excluded in full. The callee's loop takes far longer than the spin,
		// so the bound fails if the frame is not excluded.
		inside := opLatencyInstructionNanos()
		require.Greater(t, inside, float64(spin), "test needs the interpreter to run for longer than the spin")
		require.LessOrEqual(t, got.Mean, elapsed-inside+1, "time spent in the interpreter must be excluded")
	})

	t.Run("without code", func(t *testing.T) {
		opLatencyTestSetup(t)
		evm := newOpLatencyTestEVM(t)

		tx := evm.BeginOpLatencyTx()
		spinOpLatency(spin)
		// A plain transfer to an account without code runs no instructions.
		_, _, err := evm.Call(AccountRef(common.Address{}), common.Address{'e', 'o', 'a'}, nil, 100_000, new(uint256.Int))
		require.NoError(t, err)
		tx.End(21_000, 0)

		require.Empty(t, OpLatencyStats())
		stats := opLatencyTxStatsByKey(t)
		require.Len(t, stats, 1)
		got, ok := stats[opLatencyTxKey{21_000, false}]
		require.True(t, ok, "the transaction ran no code")
		require.Equal(t, uint64(1), got.Count)
		require.GreaterOrEqual(t, got.Mean, float64(spin))
	})

	t.Run("one top-level frame per call", func(t *testing.T) {
		opLatencyTestSetup(t)
		evm := newOpLatencyTestEVM(t)
		in := evm.interpreter

		frames := in.opLatencyRootFrames
		callOpLatencyCaller(t, evm) // the caller's CALL nests a second frame
		require.Equal(t, frames+1, in.opLatencyRootFrames)
		require.Nil(t, in.opLatency, "collector must be released after the top-level call")
	})

	t.Run("keys, order and reset", func(t *testing.T) {
		opLatencyTestSetup(t)
		evm := newOpLatencyTestEVM(t)

		record := func(intrinsicGas uint64, runCode bool) {
			tx := evm.BeginOpLatencyTx()
			if runCode {
				callOpLatencyCaller(t, evm)
			}
			tx.End(intrinsicGas, 0)
		}
		record(53_000, false)
		record(21_000, true)
		record(21_000, false)
		record(21_000, false)
		record(21_064, true)

		wantCounts := map[opLatencyTxKey]uint64{
			{21_000, false}: 2,
			{53_000, false}: 1,
			{21_000, true}:  1,
			{21_064, true}:  1,
		}
		gotCounts := make(map[opLatencyTxKey]uint64)
		for k, s := range opLatencyTxStatsByKey(t) {
			gotCounts[k] = s.Count
		}
		require.Equal(t, wantCounts, gotCounts)

		all := OpLatencyTxStats()
		for i := 1; i < len(all); i++ {
			prev, cur := all[i-1], all[i]
			require.True(t,
				(!prev.RanCode && cur.RanCode) || (prev.RanCode == cur.RanCode && prev.IntrinsicGas < cur.IntrinsicGas),
				"%+v must sort before %+v", prev, cur,
			)
		}

		ResetOpLatencyStats()
		require.Empty(t, OpLatencyTxStats())
		require.Empty(t, OpLatencyStats())
		record(21_000, false)
		require.Equal(t, uint64(1), opLatencyTxStatsByKey(t)[opLatencyTxKey{21_000, false}].Count)
	})

	t.Run("untimed gas", func(t *testing.T) {
		opLatencyTestSetup(t)
		evm := newOpLatencyTestEVM(t)
		for _, untimed := range []uint64{0, 125_000, 150_000} {
			tx := evm.BeginOpLatencyTx()
			tx.End(21_000+untimed, untimed)
		}
		require.Equal(t, uint64(3), opLatencyTxStatsByKey(t)[opLatencyTxKey{21_000, false}].Count, "untimed gas is left out of the key")
		txs, gas := OpLatencyUntimedTxGas()
		require.Equal(t, uint64(2), txs)
		require.Equal(t, uint64(275_000), gas)

		ResetOpLatencyStats()
		txs, gas = OpLatencyUntimedTxGas()
		require.Zero(t, txs)
		require.Zero(t, gas)
	})

	t.Run("concurrent", func(t *testing.T) {
		opLatencyTestSetup(t)

		const (
			workers      = 8
			txsPerWorker = 4
		)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			evm := newOpLatencyTestEVM(t)
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < txsPerWorker; j++ {
					tx := evm.BeginOpLatencyTx()
					if _, _, err := evm.Call(AccountRef(common.Address{}), opLatencyCaller, nil, 10_000_000, new(uint256.Int)); err != nil {
						t.Error(err)
					}
					tx.End(21_000, 0)
					// Reading concurrently with running EVMs must be safe.
					OpLatencyTxStats()
				}
			}()
		}
		wg.Wait()

		require.Equal(t, uint64(workers*txsPerWorker), opLatencyTxStatsByKey(t)[opLatencyTxKey{21_000, true}].Count)
	})
}

// Fixtures for work that is recorded on its own: precompile runs and code
// deposits. Each of them busy-waits, so that it is easy to tell whether its
// time was attributed to something else.
const (
	opLatencySpinGas      = 1234
	opLatencyInnerGas     = 200
	opLatencyOuterGas     = 100
	opLatencyMultiGas     = 300
	opLatencyStarvingGas  = 400
	opLatencyPassingGas   = 500
	opLatencyFactoryGas   = 600
	opLatencyRevertingGas = 700
	opLatencyFailingGas   = 800
)

var (
	// opLatencySpinPrecompile spins; opLatencyCallbackPrecompile spins, consumes
	// opLatencySpinGas and then calls opLatencyCallee, whose loop is recorded
	// per instruction.
	opLatencySpinPrecompile     = common.Address{'s', 'p', 'i', 'n'}
	opLatencyCallbackPrecompile = common.Address{'c', 'a', 'l', 'l', 'b', 'a', 'c', 'k'}
	// Stateful precompiles that spin, consume their own gas and then call back
	// into the EVM: the inner one calls opLatencyCallee, the outer one a
	// contract that calls the inner one, and the multi one both in turn.
	opLatencyInnerPrecompile = common.Address{'i', 'n', 'n', 'e', 'r'}
	opLatencyOuterPrecompile = common.Address{'o', 'u', 't', 'e', 'r'}
	opLatencyMultiPrecompile = common.Address{'m', 'u', 'l', 't', 'i'}
	// opLatencyStarvingPrecompile spins, consumes opLatencyStarvingGas, calls
	// opLatencyCallee and then calls opLatencySpinPrecompile with less gas than
	// it costs.
	opLatencyStarvingPrecompile = common.Address{'s', 't', 'a', 'r', 'v', 'i', 'n', 'g'}
	// opLatencyGreedyPrecompile spins and then runs out of gas, consuming all
	// of it, as coreth's precompiles do once libevm/legacy has wrapped them.
	opLatencyGreedyPrecompile = common.Address{'g', 'r', 'e', 'e', 'd', 'y'}

	opLatencySpinCaller     = common.BytesToAddress([]byte("spin caller"))
	opLatencyCallbackCaller = common.BytesToAddress([]byte("callback caller"))
	opLatencyInnerCaller    = common.BytesToAddress([]byte("inner caller"))
	opLatencyOuterCaller    = common.BytesToAddress([]byte("outer caller"))
	opLatencyMultiCaller    = common.BytesToAddress([]byte("multi caller"))
	// opLatencyStarvedCaller calls opLatencySpinPrecompile with less gas than
	// it costs.
	opLatencyStarvedCaller = common.BytesToAddress([]byte("starved caller"))
	opLatencyFactory       = common.BytesToAddress([]byte("factory"))
	// opLatencyCollidingFactory CREATE2s twice at the same address, and so do
	// opLatencyNestedFactory, which opLatencyNestedFactoryCaller calls with
	// 65535 gas, and opLatencyCallbackFactory, which
	// opLatencyFactoryPrecompile calls back into.
	opLatencyCollidingFactory    = common.BytesToAddress([]byte("colliding factory"))
	opLatencyNestedFactory       = common.BytesToAddress([]byte("nested factory"))
	opLatencyNestedFactoryCaller = common.BytesToAddress([]byte("nested factory call"))
	opLatencyCallbackFactory     = common.BytesToAddress([]byte("callback factory"))
	// opLatencyFactoryPrecompile spins, consumes opLatencyFactoryGas and then
	// calls opLatencyCallbackFactory with half the gas it has left.
	opLatencyFactoryPrecompile = common.Address{'f', 'a', 'c', 't', 'o', 'r', 'y'}
	// opLatencyPassingPrecompile spins, consumes opLatencyPassingGas and then
	// calls opLatencyCaller with too little gas for its CALL to pay for
	// itself, returning the error of that call wrapped in one of its own.
	opLatencyPassingPrecompile = common.Address{'p', 'a', 's', 's', 'i', 'n', 'g'}
	// opLatencyRevertingPrecompile and opLatencyFailingPrecompile spin, consume
	// opLatencyRevertingGas and opLatencyFailingGas, and then call
	// opLatencyReverter and opLatencyBadJumper, returning the error of that
	// call as their own.
	opLatencyRevertingPrecompile = common.Address{'r', 'e', 'v', 'e', 'r', 't', 'i', 'n', 'g'}
	opLatencyFailingPrecompile   = common.Address{'f', 'a', 'i', 'l', 'i', 'n', 'g'}
	// opLatencyStarvingCaller and opLatencyRevertingCaller call
	// opLatencyStarvingPrecompile and opLatencyRevertingPrecompile with all
	// the gas they can forward; opLatencyPassingCaller and
	// opLatencyFailingCaller call opLatencyPassingPrecompile and
	// opLatencyFailingPrecompile with opLatencyForwardedGas.
	opLatencyStarvingCaller  = common.BytesToAddress([]byte("starving caller"))
	opLatencyRevertingCaller = common.BytesToAddress([]byte("reverting caller"))
	opLatencyPassingCaller   = common.BytesToAddress([]byte("passing caller"))
	opLatencyFailingCaller   = common.BytesToAddress([]byte("failing caller"))

	// opLatencyReverter runs opLatencyRevertCode and opLatencyBadJumper
	// opLatencyBadJumpCode. opLatencyRevertCaller and opLatencyBadJumpCaller
	// call them with opLatencyForwardedGas.
	opLatencyReverter      = common.BytesToAddress([]byte("reverter"))
	opLatencyBadJumper     = common.BytesToAddress([]byte("bad jumper"))
	opLatencyRevertCaller  = common.BytesToAddress([]byte("revert caller"))
	opLatencyBadJumpCaller = common.BytesToAddress([]byte("bad jump caller"))
	// opLatencyRevertCode reverts without return data, spending only the gas
	// of its PUSHes. opLatencyBadJumpCode jumps past its own end, which fails
	// once it has spent opLatencyBadJumpGas.
	opLatencyRevertCode  = []byte{byte(PUSH1), 0, byte(PUSH1), 0, byte(REVERT)}
	opLatencyBadJumpCode = []byte{byte(PUSH1), 0xff, byte(JUMP)}

	// Calls that transfer value, into opLatencyCallee and into opLatencyPayee,
	// which has no code.
	opLatencyValueCaller         = common.BytesToAddress([]byte("value caller"))
	opLatencyValueTransferCaller = common.BytesToAddress([]byte("value transfer caller"))
	opLatencyPayee               = common.BytesToAddress([]byte("payee"))
	// Calls to opLatencyCallee by STATICCALL, DELEGATECALL and CALLCODE (which
	// transfers value), and by CALL into much memory (opLatencyMemoryCaller)
	// and into memory out of range (opLatencyOverflowCaller). The last cannot
	// pay for itself with any gas; the others cannot when given too little.
	opLatencyStaticCaller   = common.BytesToAddress([]byte("static caller"))
	opLatencyDelegateCaller = common.BytesToAddress([]byte("delegate caller"))
	opLatencyCodeCaller     = common.BytesToAddress([]byte("code caller"))
	opLatencyMemoryCaller   = common.BytesToAddress([]byte("memory caller"))
	opLatencyOverflowCaller = common.BytesToAddress([]byte("overflow caller"))
	// opLatencyStarvedCallCaller calls opLatencyCaller with too little gas for
	// opLatencyCaller's CALL to pay for itself.
	opLatencyStarvedCallCaller = common.BytesToAddress([]byte("starved call caller"))

	// opLatencyInitCode returns 10 bytes of code, whose deposit costs 2000 gas.
	opLatencyInitCode = []byte{
		byte(PUSH1), 10, // size
		byte(PUSH1), 0, // offset
		byte(RETURN),
	}
	// opLatencyFactoryCode CREATEs a contract with opLatencyInitCode.
	opLatencyFactoryCode = []byte{
		byte(PUSH5), opLatencyInitCode[0], opLatencyInitCode[1], opLatencyInitCode[2], opLatencyInitCode[3], opLatencyInitCode[4],
		byte(PUSH1), 0,
		byte(MSTORE),                              // the init code is now at offset 27
		byte(PUSH1), byte(len(opLatencyInitCode)), // size
		byte(PUSH1), 32 - byte(len(opLatencyInitCode)), // offset
		byte(PUSH1), 0, // value
		byte(CREATE),
		byte(POP),
		byte(STOP),
	}
	// opLatencyCollidingFactoryCode CREATE2s a contract without init code
	// twice with the same salt, so that the second creation finds its address
	// taken.
	opLatencyCollidingFactoryCode = []byte{
		byte(PUSH1), 0, // salt
		byte(PUSH1), 0, // size
		byte(PUSH1), 0, // offset
		byte(PUSH1), 0, // value
		byte(CREATE2),
		byte(POP),
		byte(PUSH1), 0,
		byte(PUSH1), 0,
		byte(PUSH1), 0,
		byte(PUSH1), 0,
		byte(CREATE2),
		byte(POP),
		byte(STOP),
	}
)

// opLatencyFactorySetupGas is the gas that opLatencyFactoryCode spends before
// its CREATE: five PUSHes, and an MSTORE that expands memory by a word.
const opLatencyFactorySetupGas = 5*GasFastestStep + GasFastestStep + params.MemoryGas

// opLatencyBadJumpGas is the gas that opLatencyBadJumpCode spends: a PUSH1 and
// a JUMP.
const opLatencyBadJumpGas = GasFastestStep + GasMidStep

// opLatencyForwardedGas is the gas that opLatencyRevertCaller,
// opLatencyBadJumpCaller, opLatencyPassingCaller and opLatencyFailingCaller
// forward.
const opLatencyForwardedGas = 50_000

type opLatencySpinPrecompileContract struct{ spin int64 }

func (opLatencySpinPrecompileContract) RequiredGas([]byte) uint64 { return opLatencySpinGas }

func (p opLatencySpinPrecompileContract) Run([]byte) ([]byte, error) {
	spinOpLatency(p.spin)
	return nil, nil
}

// opLatencyStatefulPrecompile returns a precompile that spins, consumes gas and
// then calls each of targets in turn, with half of the gas it has left.
func opLatencyStatefulPrecompile(spin int64, gas uint64, targets ...common.Address) libevm.PrecompiledContract {
	return NewStatefulPrecompile(func(env PrecompileEnvironment, _ []byte) ([]byte, error) {
		spinOpLatency(spin)
		if !env.UseGas(gas) {
			return nil, ErrOutOfGas
		}
		for _, target := range targets {
			if _, err := env.Call(target, nil, env.Gas()/2, new(uint256.Int)); err != nil {
				return nil, err
			}
		}
		return nil, nil
	})
}

// opLatencyCallCodeOf returns code that makes a single call of kind op to
// target, forwarding all the gas it can, returning into retSize bytes of memory
// at retOffset and, if op is CALL or CALLCODE, transferring value. The
// instructions before the call cost [opLatencyCallSetupGas].
func opLatencyCallCodeOf(op OpCode, target common.Address, value byte, retOffset *uint256.Int, retSize uint16) []byte {
	offset := retOffset.Bytes32()
	code := append([]byte{byte(PUSH2), byte(retSize >> 8), byte(retSize), byte(PUSH32)}, offset[:]...)
	code = append(code, byte(PUSH1), 0, byte(PUSH1), 0) // input size and offset
	if op == CALL || op == CALLCODE {
		code = append(code, byte(PUSH1), value)
	}
	code = append(append(code, byte(PUSH20)), target.Bytes()...)
	return append(code, byte(GAS), byte(op), byte(POP), byte(STOP))
}

// opLatencyCallSetupGas returns the gas that code from [opLatencyCallCodeOf]
// spends before its call. It is also that of [opLatencyCallCode].
func opLatencyCallSetupGas(op OpCode) uint64 {
	if op == CALL || op == CALLCODE {
		return 6*GasFastestStep + GasQuickStep
	}
	return 5*GasFastestStep + GasQuickStep
}

// opLatencyCallCodeWithGas returns code that makes a single CALL to target,
// forwarding the given gas.
func opLatencyCallCodeWithGas(target common.Address, gas uint16) []byte {
	return append(append([]byte{
		byte(PUSH1), 0, // return size
		byte(PUSH1), 0, // return offset
		byte(PUSH1), 0, // input size
		byte(PUSH1), 0, // input offset
		byte(PUSH1), 0, // value
		byte(PUSH20),
	}, target.Bytes()...),
		byte(PUSH2), byte(gas>>8), byte(gas),
		byte(CALL),
		byte(POP),
		byte(STOP),
	)
}

// opLatencySpinSetCode makes every code deposit spin.
type opLatencySpinSetCode struct {
	StateDB
	spin int64
}

func (s opLatencySpinSetCode) SetCode(addr common.Address, code []byte) {
	spinOpLatency(s.spin)
	s.StateDB.SetCode(addr, code)
}

// newOpLatencySideTestEVM returns an EVM whose precompile runs and code
// deposits each take at least spin nanoseconds.
func newOpLatencySideTestEVM(t *testing.T, spin int64) *EVM {
	t.Helper()
	hooks := &hookstest.Stub{
		PrecompileOverrides: map[common.Address]libevm.PrecompiledContract{
			opLatencySpinPrecompile: opLatencySpinPrecompileContract{spin},
			opLatencyCallbackPrecompile: NewStatefulPrecompile(func(env PrecompileEnvironment, _ []byte) ([]byte, error) {
				spinOpLatency(spin)
				if !env.UseGas(opLatencySpinGas) {
					return nil, ErrOutOfGas
				}
				return env.Call(opLatencyCallee, nil, env.Gas(), new(uint256.Int))
			}),
			opLatencyInnerPrecompile:   opLatencyStatefulPrecompile(spin, opLatencyInnerGas, opLatencyCallee),
			opLatencyOuterPrecompile:   opLatencyStatefulPrecompile(spin, opLatencyOuterGas, opLatencyInnerCaller),
			opLatencyMultiPrecompile:   opLatencyStatefulPrecompile(spin, opLatencyMultiGas, opLatencyCallee, opLatencyInnerCaller),
			opLatencyFactoryPrecompile: opLatencyStatefulPrecompile(spin, opLatencyFactoryGas, opLatencyCallbackFactory),
			opLatencyPassingPrecompile: NewStatefulPrecompile(func(env PrecompileEnvironment, _ []byte) ([]byte, error) {
				spinOpLatency(spin)
				if !env.UseGas(opLatencyPassingGas) {
					return nil, ErrOutOfGas
				}
				ret, err := env.Call(opLatencyCaller, nil, opLatencyCallSetupGas(CALL)+50, new(uint256.Int))
				if err != nil {
					err = fmt.Errorf("calling back: %w", err)
				}
				return ret, err
			}),
			opLatencyRevertingPrecompile: opLatencyStatefulPrecompile(spin, opLatencyRevertingGas, opLatencyReverter),
			opLatencyFailingPrecompile:   opLatencyStatefulPrecompile(spin, opLatencyFailingGas, opLatencyBadJumper),
			opLatencyGreedyPrecompile: NewStatefulPrecompile(func(env PrecompileEnvironment, _ []byte) ([]byte, error) {
				spinOpLatency(spin)
				env.UseGas(env.Gas())
				return nil, ErrOutOfGas
			}),
			opLatencyStarvingPrecompile: NewStatefulPrecompile(func(env PrecompileEnvironment, _ []byte) ([]byte, error) {
				spinOpLatency(spin)
				if !env.UseGas(opLatencyStarvingGas) {
					return nil, ErrOutOfGas
				}
				if _, err := env.Call(opLatencyCallee, nil, env.Gas()/2, new(uint256.Int)); err != nil {
					return nil, err
				}
				if _, err := env.Call(opLatencySpinPrecompile, nil, opLatencySpinGas-1, new(uint256.Int)); !errors.Is(err, ErrOutOfGas) {
					return nil, fmt.Errorf("calling a precompile with too little gas: got error %v, want %v", err, ErrOutOfGas)
				}
				return nil, nil
			}),
		},
	}
	hooks.Register(t)

	statedb, err := state.New(types.EmptyRootHash, state.NewDatabase(rawdb.NewMemoryDatabase()), nil)
	require.NoError(t, err)
	for addr, code := range map[common.Address][]byte{
		opLatencyCallee:         opLatencyCalleeCode,
		opLatencyCaller:         opLatencyCallerCode,
		opLatencySpinCaller:     opLatencyCallCode(opLatencySpinPrecompile),
		opLatencyCallbackCaller: opLatencyCallCode(opLatencyCallbackPrecompile),
		opLatencyInnerCaller:    opLatencyCallCode(opLatencyInnerPrecompile),
		opLatencyOuterCaller:    opLatencyCallCode(opLatencyOuterPrecompile),
		opLatencyMultiCaller:    opLatencyCallCode(opLatencyMultiPrecompile),
		opLatencyStarvedCaller:  opLatencyCallCodeWithGas(opLatencySpinPrecompile, opLatencySpinGas-1),
		opLatencyFactory:        opLatencyFactoryCode,

		opLatencyStarvingCaller:  opLatencyCallCode(opLatencyStarvingPrecompile),
		opLatencyRevertingCaller: opLatencyCallCode(opLatencyRevertingPrecompile),
		opLatencyPassingCaller:   opLatencyCallCodeWithGas(opLatencyPassingPrecompile, opLatencyForwardedGas),
		opLatencyFailingCaller:   opLatencyCallCodeWithGas(opLatencyFailingPrecompile, opLatencyForwardedGas),

		opLatencyReverter:      opLatencyRevertCode,
		opLatencyBadJumper:     opLatencyBadJumpCode,
		opLatencyRevertCaller:  opLatencyCallCodeWithGas(opLatencyReverter, opLatencyForwardedGas),
		opLatencyBadJumpCaller: opLatencyCallCodeWithGas(opLatencyBadJumper, opLatencyForwardedGas),

		opLatencyCollidingFactory:    opLatencyCollidingFactoryCode,
		opLatencyNestedFactory:       opLatencyCollidingFactoryCode,
		opLatencyNestedFactoryCaller: opLatencyCallCodeWithGas(opLatencyNestedFactory, 65535),
		opLatencyCallbackFactory:     opLatencyCollidingFactoryCode,

		opLatencyValueCaller:         opLatencyCallCodeOf(CALL, opLatencyCallee, 1, new(uint256.Int), 0),
		opLatencyValueTransferCaller: opLatencyCallCodeOf(CALL, opLatencyPayee, 1, new(uint256.Int), 0),
		opLatencyStaticCaller:        opLatencyCallCodeOf(STATICCALL, opLatencyCallee, 0, new(uint256.Int), 0),
		opLatencyDelegateCaller:      opLatencyCallCodeOf(DELEGATECALL, opLatencyCallee, 0, new(uint256.Int), 0),
		opLatencyCodeCaller:          opLatencyCallCodeOf(CALLCODE, opLatencyCallee, 1, new(uint256.Int), 0),
		opLatencyMemoryCaller:        opLatencyCallCodeOf(CALL, opLatencyCallee, 0, new(uint256.Int), 0xffff),
		opLatencyOverflowCaller:      opLatencyCallCodeOf(CALL, opLatencyCallee, 0, new(uint256.Int).SetAllOne(), 1),
		opLatencyStarvedCallCaller:   opLatencyCallCodeWithGas(opLatencyCaller, uint16(opLatencyCallSetupGas(CALL))+50),
	} {
		statedb.CreateAccount(addr)
		statedb.SetCode(addr, code)
	}
	statedb.Finalise(true)

	vmctx := BlockContext{
		BlockNumber: big.NewInt(1),
		Transfer:    func(StateDB, common.Address, common.Address, *uint256.Int) {},
		CanTransfer: func(StateDB, common.Address, *uint256.Int) bool { return true },
	}
	return NewEVM(vmctx, TxContext{}, opLatencySpinSetCode{statedb, spin}, params.AllEthashProtocolChanges, Config{})
}

// opLatencyOpNanos returns the total latency recorded for op, at any gas.
func opLatencyOpNanos(op OpCode) float64 {
	var total float64
	for _, s := range OpLatencyStats() {
		if s.Op == op {
			total += s.Mean * float64(s.Count)
		}
	}
	return total
}

func TestOpLatencySideWork(t *testing.T) {
	const (
		spin = 2_000_000 // nanoseconds taken by every precompile run and code deposit
		// Far more than anything recorded takes, other than the spins and the
		// callee's loop.
		small = spin / 2
	)
	opLatencyTestSetup(t)
	evm := newOpLatencySideTestEVM(t, spin)
	sender := AccountRef(common.Address{'s', 'e', 'n', 'd', 'e', 'r'})

	// applyTx records fn as one transaction and returns its only sample.
	applyTx := func(t *testing.T, fn func() error) OpLatencyTxStat {
		t.Helper()
		ResetOpLatencyStats()
		tx := evm.BeginOpLatencyTx()
		require.NoError(t, fn())
		tx.End(21_000, 0)
		txs := OpLatencyTxStats()
		require.Len(t, txs, 1)
		require.Equal(t, uint64(1), txs[0].Count)
		return txs[0]
	}
	call := func(addr common.Address) func() error {
		return func() error {
			_, _, err := evm.Call(sender, addr, nil, 10_000_000, new(uint256.Int))
			return err
		}
	}
	// onlyPrecompileRun returns the only precompile run recorded.
	onlyPrecompileRun := func(t *testing.T, addr common.Address) OpLatencyPrecompileStat {
		t.Helper()
		runs := OpLatencyPrecompileStats()
		require.Len(t, runs, 1)
		require.Equal(t, addr, runs[0].Address)
		require.Equal(t, uint64(1), runs[0].Count)
		require.GreaterOrEqual(t, runs[0].Mean, float64(spin))
		return runs[0]
	}

	t.Run("precompile called by an instruction", func(t *testing.T) {
		tx := applyTx(t, call(opLatencySpinCaller))
		run := onlyPrecompileRun(t, opLatencySpinPrecompile)
		require.Equal(t, uint64(opLatencySpinGas), run.Gas)
		require.Less(t, opLatencyOpNanos(CALL), float64(small), "the CALL must exclude the precompile")
		require.True(t, tx.RanCode)
		require.Less(t, tx.Mean, float64(small), "the transaction must exclude the precompile")
	})

	t.Run("precompile called by a transaction", func(t *testing.T) {
		tx := applyTx(t, call(opLatencySpinPrecompile))
		run := onlyPrecompileRun(t, opLatencySpinPrecompile)
		require.Equal(t, uint64(opLatencySpinGas), run.Gas)
		require.Empty(t, OpLatencyStats())
		require.False(t, tx.RanCode)
		require.Less(t, tx.Mean, float64(small), "the transaction must exclude the precompile")
	})

	// The callee's instructions are recorded per instruction, so the
	// precompile's latency must exclude them, while whatever called the
	// precompile must exclude both.
	checkCallback := func(t *testing.T) {
		t.Helper()
		run := onlyPrecompileRun(t, opLatencyCallbackPrecompile)
		require.Equal(t, uint64(opLatencySpinGas), run.Gas, "the precompile's gas must exclude that of the frame it called")
		require.Equal(t, uint64(opLatencyLoopIters), opLatencyStatsByKey(t)[opLatencyKey{JUMPI, GasSlowStep}].Count)
		loop := opLatencyInstructionNanos() - opLatencyOpNanos(CALL)
		require.Greater(t, loop, float64(small), "test needs the callee to run for longer")
		require.Less(t, run.Mean, float64(spin)+loop/2, "the precompile must exclude the frame it called")
	}

	t.Run("precompile calling back into the EVM, called by an instruction", func(t *testing.T) {
		tx := applyTx(t, call(opLatencyCallbackCaller))
		checkCallback(t)
		require.Less(t, opLatencyOpNanos(CALL), float64(small), "the CALL must exclude the precompile")
		require.Less(t, tx.Mean, float64(small), "the transaction must exclude the precompile")
	})

	t.Run("precompile calling back into the EVM, called by a transaction", func(t *testing.T) {
		tx := applyTx(t, call(opLatencyCallbackPrecompile))
		checkCallback(t)
		require.True(t, tx.RanCode, "the precompile ran code")
		require.Less(t, tx.Mean, float64(small), "the transaction must exclude the precompile")
	})

	checkDeposit := func(t *testing.T) {
		t.Helper()
		deposits := OpLatencyCodeDepositStats()
		require.Len(t, deposits, 1)
		require.Equal(t, uint64(10*params.CreateDataGas), deposits[0].Gas)
		require.Equal(t, uint64(1), deposits[0].Count)
		require.GreaterOrEqual(t, deposits[0].Mean, float64(spin))
		require.Empty(t, OpLatencyPrecompileStats())
	}

	t.Run("code deposit by an instruction", func(t *testing.T) {
		tx := applyTx(t, call(opLatencyFactory))
		checkDeposit(t)
		var returns uint64
		for _, s := range OpLatencyStats() {
			if s.Op == RETURN {
				returns += s.Count
			}
		}
		require.Equal(t, uint64(1), returns, "the init code ran")
		require.Less(t, opLatencyOpNanos(CREATE), float64(small), "the CREATE must exclude the deposit")
		require.Less(t, tx.Mean, float64(small), "the transaction must exclude the deposit")
	})

	t.Run("code deposit by a transaction", func(t *testing.T) {
		tx := applyTx(t, func() error {
			_, _, _, err := evm.Create(sender, opLatencyInitCode, 10_000_000, new(uint256.Int))
			return err
		})
		checkDeposit(t)
		require.True(t, tx.RanCode, "the init code ran")
		require.Less(t, tx.Mean, float64(small), "the transaction must exclude the deposit")
	})

	t.Run("reset", func(t *testing.T) {
		ResetOpLatencyStats()
		tx := evm.BeginOpLatencyTx()
		require.NoError(t, call(opLatencyFactory)())
		require.NoError(t, call(opLatencySpinPrecompile)())
		_, _, err := evm.Call(sender, opLatencyCaller, nil, opLatencyCallSetupGas(CALL)+50, new(uint256.Int))
		require.ErrorIs(t, err, ErrOutOfGas)
		require.NoError(t, call(opLatencyCollidingFactory)())
		tx.End(21_000+5, 5)
		task := evm.BeginOpLatencyTask()
		task.End(OpLatencyExecuteTask, 1)
		require.NotEmpty(t, OpLatencyTaskStats())
		require.NotEmpty(t, OpLatencyStats())
		require.NotEmpty(t, OpLatencyPrecompileStats())
		require.NotEmpty(t, OpLatencyCodeDepositStats())
		require.NotEmpty(t, OpLatencyCallOutOfGasStats())
		require.NotEmpty(t, OpLatencyCreateCollisionStats())
		require.NotEmpty(t, OpLatencyTxStats())
		txs, _ := OpLatencyUntimedTxGas()
		require.Equal(t, uint64(1), txs)
		ResetOpLatencyStats()
		require.Empty(t, OpLatencyStats())
		require.Empty(t, OpLatencyPrecompileStats())
		require.Empty(t, OpLatencyCodeDepositStats())
		require.Empty(t, OpLatencyCallOutOfGasStats())
		require.Empty(t, OpLatencyCreateCollisionStats())
		require.Empty(t, OpLatencyTxStats())
		require.Empty(t, OpLatencyTaskStats())
		txs, gas := OpLatencyUntimedTxGas()
		require.Zero(t, txs)
		require.Zero(t, gas)
	})
}

// TestOpLatencyTask checks, under a fake clock, exactly what the samples of a
// parallel executor's task and of the transactions applied in it cover.
func TestOpLatencyTask(t *testing.T) {
	const (
		spin = 100_000
		// Work of the task's own, which its sample must cover, and work that
		// its sample must leave out.
		mine  = 7
		other = 1_000_000
	)
	opLatencyTestSetup(t)
	useOpLatencyFakeClock(t)
	evm := newOpLatencySideTestEVM(t, spin)
	sender := AccountRef(common.Address{'s', 'e', 'n', 'd', 'e', 'r'})

	// A worker applies transactions before the task, which the task must not
	// count.
	prev := evm.BeginOpLatencyTx()
	spinOpLatency(other)
	prev.Discard()

	task := evm.BeginOpLatencyTask()
	spinOpLatency(mine)
	task.Pause()
	spinOpLatency(other) // such as the executor timing the task
	task.Resume()
	spinOpLatency(mine)

	// A transaction calling a precompile, whose sample starts after work of
	// neither the transaction's nor the task's, such as working out what to
	// key the transaction by.
	tx := evm.BeginOpLatencyTx()
	spinOpLatency(other)
	tx.Start()
	_, _, err := evm.Call(sender, opLatencySpinPrecompile, nil, 10_000_000, new(uint256.Int))
	require.NoError(t, err)
	tx.End(21_000, 0)
	spinOpLatency(mine)

	// A transaction that is not applied after all.
	tx = evm.BeginOpLatencyTx()
	spinOpLatency(other)
	tx.Discard()
	spinOpLatency(mine)

	task.End(OpLatencyValidateTask, 1)

	require.Equal(t, []OpLatencyTaskStat{{
		Kind:  OpLatencyValidateTask,
		Gas:   1,
		Count: 1,
		// One read for each pause and each transaction applied.
		Mean:  4*mine + 1 + 1 + 2,
		Reads: 1 + 1 + 2,
	}}, OpLatencyTaskStats())
	require.Equal(t, []OpLatencyTxStat{{
		IntrinsicGas: 21_000,
		Count:        1,
		// One read for the precompile run cut out of it.
		Mean:  2,
		Reads: 2,
	}}, OpLatencyTxStats())
	runs := OpLatencyPrecompileStats()
	require.Len(t, runs, 1)
	require.Equal(t, float64(spin+1), runs[0].Mean)

	t.Run("zero task", func(t *testing.T) {
		ResetOpLatencyStats()
		var task OpLatencyTask
		task.Pause()
		task.Resume()
		task.End(OpLatencyExecuteTask, 1)
		require.Empty(t, OpLatencyTaskStats())
	})
}

// requireOpLatencyRows requires got to hold exactly the rows of want, which is
// empty if no rows should have been recorded.
func requireOpLatencyRows[T any](t *testing.T, want, got []T) {
	t.Helper()
	if len(want) == 0 {
		require.Empty(t, got)
		return
	}
	require.Equal(t, want, got)
}

// TestOpLatencyExact checks, under a fake clock, exactly what every sample
// covers. Each must be the number of clock reads that it reports including,
// plus the simulated work that it alone is meant to cover.
func TestOpLatencyExact(t *testing.T) {
	const spin = 1_000_000 // simulated nanoseconds of most precompile runs and of every code deposit
	opLatencyTestSetup(t)
	useOpLatencyFakeClock(t)
	evm := newOpLatencySideTestEVM(t, spin)
	sender := AccountRef(common.Address{'s', 'e', 'n', 'd', 'e', 'r'})

	// call, starve and create return functions that apply a message and return
	// the gas it used.
	call := func(addr common.Address, gas uint64) func(*testing.T) uint64 {
		return func(t *testing.T) uint64 {
			t.Helper()
			_, left, err := evm.Call(sender, addr, nil, gas, new(uint256.Int))
			require.NoError(t, err)
			return gas - left
		}
	}
	// starve is call for a message that runs out of gas.
	starve := func(addr common.Address, gas uint64) func(*testing.T) uint64 {
		return func(t *testing.T) uint64 {
			t.Helper()
			_, left, err := evm.Call(sender, addr, nil, gas, new(uint256.Int))
			require.ErrorIs(t, err, ErrOutOfGas)
			require.Zero(t, left)
			return gas
		}
	}
	// fail is call for a message that fails with want.
	fail := func(addr common.Address, gas uint64, want error) func(*testing.T) uint64 {
		return func(t *testing.T) uint64 {
			t.Helper()
			_, left, err := evm.Call(sender, addr, nil, gas, new(uint256.Int))
			require.ErrorIs(t, err, want)
			return gas - left
		}
	}
	// collide is create for a message whose contract's address is already
	// taken, as it gives the address a nonce first. It burns all its gas,
	// collisionGas.
	const collisionGas = 100_000
	collide := func(t *testing.T) uint64 {
		t.Helper()
		addr := crypto.CreateAddress(sender.Address(), evm.StateDB.GetNonce(sender.Address()))
		evm.StateDB.SetNonce(addr, 1)
		_, _, left, err := evm.Create(sender, opLatencyInitCode, collisionGas, new(uint256.Int))
		require.ErrorIs(t, err, ErrContractAddressCollision)
		require.Zero(t, left)
		return collisionGas
	}
	create := func(code []byte) func(*testing.T) uint64 {
		return func(t *testing.T) uint64 {
			t.Helper()
			const gas = 10_000_000
			_, _, left, err := evm.Create(sender, code, gas, new(uint256.Int))
			require.NoError(t, err)
			return gas - left
		}
	}
	// precompile is the only sample of a run of the precompile at addr that
	// consumed gas, spun, and includes reads clock reads.
	precompile := func(addr common.Address, gas uint64, spin, reads float64) OpLatencyPrecompileStat {
		return OpLatencyPrecompileStat{Address: addr, Gas: gas, Count: 1, Mean: spin + reads, Reads: reads}
	}
	// starved is the only sample of a call to opLatencySpinPrecompile that was
	// supplied with too little gas to run it.
	starved := OpLatencyPrecompileStat{Address: opLatencySpinPrecompile, Gas: opLatencySpinGas - 1, OutOfGas: true, Count: 1, Mean: 1, Reads: 1}
	// precompileOutOfGas is the only sample of a call to a stateful
	// precompile at addr that spun and then ran out of gas.
	precompileOutOfGas := func(addr common.Address, gas uint64) OpLatencyPrecompileStat {
		return OpLatencyPrecompileStat{Address: addr, Gas: gas, OutOfGas: true, Count: 1, Mean: spin + 1, Reads: 1}
	}
	// callOutOfGas is the only sample of a call- or create-family instruction
	// op that could not pay for itself, when its frame had gas left.
	callOutOfGas := func(op OpCode, gas uint64) OpLatencyStat {
		return OpLatencyStat{Op: op, Gas: gas, Count: 1, Mean: 1, Reads: 1}
	}
	// collision is the only sample of a creation instruction op that found
	// its address taken, costing its frame gas.
	collision := func(op OpCode, gas uint64) OpLatencyStat {
		return OpLatencyStat{Op: op, Gas: gas, Count: 1, Mean: 1, Reads: 1}
	}
	// collidingLeft, nestedLeft and callbackLeft are the gas that a factory
	// running opLatencyCollidingFactoryCode has left once it has paid for its
	// second CREATE2, the first having returned all the gas it was given:
	// opLatencyCollidingFactory called with 10M gas, opLatencyNestedFactory
	// and opLatencyCallbackFactory when opLatencyFactoryPrecompile is.
	const (
		factorySpent  = 8*GasFastestStep + 2*params.Create2Gas + GasQuickStep
		collidingLeft = 10_000_000 - factorySpent
		nestedLeft    = 65535 - factorySpent
		callbackLeft  = (10_000_000-opLatencyFactoryGas)/2 - factorySpent
	)
	// deposit is the only sample of a code deposit that consumed gas.
	deposit := func(gas uint64) OpLatencyCodeDepositStat {
		return OpLatencyCodeDepositStat{Gas: gas, Count: 1, Mean: spin + 1, Reads: 1}
	}
	const callee = opLatencyLoopIters // JUMPIs per run of opLatencyCallee

	for _, tt := range []struct {
		name string
		// apply applies the transaction's message and returns the gas it used.
		apply func(*testing.T) uint64
		// ops is the number of clock reads per sample of each opcode that cuts
		// anything out; every other opcode must read the clock once.
		ops           map[OpCode]float64
		jumpis        uint64 // how many JUMPIs must be recorded
		precompiles   []OpLatencyPrecompileStat
		deposits      []OpLatencyCodeDepositStat
		callsOutOfGas []OpLatencyStat
		collisions    []OpLatencyStat
		// unrecorded is the gas used but recorded nowhere: that burned by a
		// frame that failed other than with a revert or at a call or creation
		// that could not pay for itself, by a precompile that failed other
		// than with a revert or out of gas, or by a transaction's creation
		// that found its address taken.
		unrecorded uint64
		ranCode    bool
		txReads    float64
	}{
		{
			name:    "transfer",
			apply:   call(common.Address{'e', 'o', 'a'}, 100_000),
			txReads: 1,
		},
		{
			name:    "call into code",
			apply:   call(opLatencyCaller, 10_000_000),
			ops:     map[OpCode]float64{CALL: 2},
			jumpis:  callee,
			ranCode: true,
			txReads: 2,
		},
		{
			name:        "precompile called by an instruction",
			apply:       call(opLatencySpinCaller, 10_000_000),
			ops:         map[OpCode]float64{CALL: 2},
			precompiles: []OpLatencyPrecompileStat{precompile(opLatencySpinPrecompile, opLatencySpinGas, spin, 1)},
			ranCode:     true,
			txReads:     2,
		},
		{
			name:        "precompile called by a transaction",
			apply:       call(opLatencySpinPrecompile, 10_000_000),
			precompiles: []OpLatencyPrecompileStat{precompile(opLatencySpinPrecompile, opLatencySpinGas, spin, 1)},
			txReads:     2,
		},
		{
			name:        "precompile calling back, called by an instruction",
			apply:       call(opLatencyCallbackCaller, 10_000_000),
			ops:         map[OpCode]float64{CALL: 2},
			jumpis:      callee,
			precompiles: []OpLatencyPrecompileStat{precompile(opLatencyCallbackPrecompile, opLatencySpinGas, spin, 2)},
			ranCode:     true,
			txReads:     2,
		},
		{
			name:        "precompile calling back, called by a transaction",
			apply:       call(opLatencyCallbackPrecompile, 10_000_000),
			jumpis:      callee,
			precompiles: []OpLatencyPrecompileStat{precompile(opLatencyCallbackPrecompile, opLatencySpinGas, spin, 2)},
			ranCode:     true,
			txReads:     2,
		},
		{
			name:   "nested precompiles",
			apply:  call(opLatencyOuterCaller, 10_000_000),
			ops:    map[OpCode]float64{CALL: 2},
			jumpis: callee,
			precompiles: []OpLatencyPrecompileStat{
				precompile(opLatencyInnerPrecompile, opLatencyInnerGas, spin, 2),
				precompile(opLatencyOuterPrecompile, opLatencyOuterGas, spin, 2),
			},
			ranCode: true,
			txReads: 2,
		},
		{
			name:   "nested precompiles, called by a transaction",
			apply:  call(opLatencyOuterPrecompile, 10_000_000),
			ops:    map[OpCode]float64{CALL: 2},
			jumpis: callee,
			precompiles: []OpLatencyPrecompileStat{
				precompile(opLatencyInnerPrecompile, opLatencyInnerGas, spin, 2),
				precompile(opLatencyOuterPrecompile, opLatencyOuterGas, spin, 2),
			},
			ranCode: true,
			txReads: 2,
		},
		{
			name:   "precompile calling back twice",
			apply:  call(opLatencyMultiCaller, 10_000_000),
			ops:    map[OpCode]float64{CALL: 2},
			jumpis: 2 * callee,
			precompiles: []OpLatencyPrecompileStat{
				precompile(opLatencyInnerPrecompile, opLatencyInnerGas, spin, 2),
				precompile(opLatencyMultiPrecompile, opLatencyMultiGas, spin, 3),
			},
			ranCode: true,
			txReads: 2,
		},
		{
			name:   "precompile calling back twice, called by a transaction",
			apply:  call(opLatencyMultiPrecompile, 10_000_000),
			ops:    map[OpCode]float64{CALL: 2},
			jumpis: 2 * callee,
			precompiles: []OpLatencyPrecompileStat{
				precompile(opLatencyInnerPrecompile, opLatencyInnerGas, spin, 2),
				precompile(opLatencyMultiPrecompile, opLatencyMultiGas, spin, 3),
			},
			ranCode: true,
			txReads: 2,
		},
		{
			// The precompile does not run, but finding that out is recorded on
			// its own, against the gas burned, and cut out of the CALL.
			name:        "precompile out of gas, called by an instruction",
			apply:       call(opLatencyStarvedCaller, 10_000_000),
			ops:         map[OpCode]float64{CALL: 2},
			precompiles: []OpLatencyPrecompileStat{starved},
			ranCode:     true,
			txReads:     2,
		},
		{
			name:        "precompile out of gas, called by a transaction",
			apply:       starve(opLatencySpinPrecompile, opLatencySpinGas-1),
			precompiles: []OpLatencyPrecompileStat{starved},
			txReads:     2,
		},
		{
			// coreth's precompiles report the gas they have left, and
			// libevm/legacy consumes the rest: all of it if they run out.
			name:        "stateful precompile out of gas, as coreth's are",
			apply:       starve(opLatencyGreedyPrecompile, 5_000),
			precompiles: []OpLatencyPrecompileStat{precompileOutOfGas(opLatencyGreedyPrecompile, 5_000)},
			txReads:     2,
		},
		{
			name:        "stateful precompile out of gas while running",
			apply:       starve(opLatencyInnerPrecompile, opLatencyInnerGas-1),
			precompiles: []OpLatencyPrecompileStat{precompileOutOfGas(opLatencyInnerPrecompile, opLatencyInnerGas-1)},
			txReads:     2,
		},
		{
			// The precompile's gas leaves out that burned by the call it made.
			name:   "precompile calling back into a precompile that runs out of gas",
			apply:  call(opLatencyStarvingPrecompile, 10_000_000),
			jumpis: callee,
			precompiles: []OpLatencyPrecompileStat{
				starved,
				precompile(opLatencyStarvingPrecompile, opLatencyStarvingGas, spin, 3),
			},
			ranCode: true,
			txReads: 2,
		},
		{
			// In a frame, the run of the precompile that the precompile calls
			// is cut out of it through the same tallies as the frame it calls
			// back into.
			name:   "precompile calling back into a precompile that runs out of gas, called by an instruction",
			apply:  call(opLatencyStarvingCaller, 10_000_000),
			ops:    map[OpCode]float64{CALL: 2},
			jumpis: callee,
			precompiles: []OpLatencyPrecompileStat{
				starved,
				precompile(opLatencyStarvingPrecompile, opLatencyStarvingGas, spin, 3),
			},
			ranCode: true,
			txReads: 2,
		},
		{
			name: "precompile run and out of gas",
			apply: func(t *testing.T) uint64 {
				return call(opLatencySpinPrecompile, 10_000_000)(t) + starve(opLatencySpinPrecompile, opLatencySpinGas-1)(t)
			},
			precompiles: []OpLatencyPrecompileStat{
				precompile(opLatencySpinPrecompile, opLatencySpinGas, spin, 1),
				starved,
			},
			txReads: 3,
		},
		{
			name:     "code deposit by an instruction",
			apply:    call(opLatencyFactory, 10_000_000),
			ops:      map[OpCode]float64{CREATE: 3}, // init code and deposit
			deposits: []OpLatencyCodeDepositStat{deposit(10 * params.CreateDataGas)},
			ranCode:  true,
			txReads:  2,
		},
		{
			name:     "code deposit by a transaction",
			apply:    create(opLatencyInitCode),
			deposits: []OpLatencyCodeDepositStat{deposit(10 * params.CreateDataGas)},
			ranCode:  true,
			txReads:  3,
		},
		{
			name:     "contract without init code created by a transaction",
			apply:    create(nil),
			deposits: []OpLatencyCodeDepositStat{deposit(0)},
			txReads:  2,
		},
		{
			// The callee does not run, so the stipend comes back.
			name:    "value transfer to an account without code",
			apply:   call(opLatencyValueTransferCaller, 10_000_000),
			ranCode: true,
			txReads: 2,
		},
		{
			name:    "value transfer into code",
			apply:   call(opLatencyValueCaller, 10_000_000),
			ops:     map[OpCode]float64{CALL: 2},
			jumpis:  callee,
			ranCode: true,
			txReads: 2,
		},
		{
			name:          "call out of gas, called by a transaction",
			apply:         starve(opLatencyCaller, opLatencyCallSetupGas(CALL)+50),
			callsOutOfGas: []OpLatencyStat{callOutOfGas(CALL, 50)},
			ranCode:       true,
			txReads:       2,
		},
		{
			// The frame that runs out is cut out of the CALL that started it.
			name:          "call out of gas in a nested frame",
			apply:         call(opLatencyStarvedCallCaller, 10_000_000),
			ops:           map[OpCode]float64{CALL: 2},
			callsOutOfGas: []OpLatencyStat{callOutOfGas(CALL, 50)},
			ranCode:       true,
			txReads:       2,
		},
		{
			name:          "static call out of gas",
			apply:         starve(opLatencyStaticCaller, opLatencyCallSetupGas(STATICCALL)+50),
			callsOutOfGas: []OpLatencyStat{callOutOfGas(STATICCALL, 50)},
			ranCode:       true,
			txReads:       2,
		},
		{
			name:    "callcode transferring value",
			apply:   call(opLatencyCodeCaller, 10_000_000),
			ops:     map[OpCode]float64{CALLCODE: 2},
			jumpis:  callee,
			ranCode: true,
			txReads: 2,
		},
		{
			// opLatencyCallee's PUSH2 takes 3 gas and each loop 26, so 38 loops
			// run, then JUMPDEST, PUSH1 and SWAP1, and SUB runs out with 2 left.
			name:       "out of gas at an instruction other than a call",
			apply:      starve(opLatencyCallee, 1_000),
			jumpis:     38,
			unrecorded: 2,
			ranCode:    true,
			txReads:    2,
		},
		{
			// A failing frame takes one more clock read, to tell how it
			// failed. Like the frame, it is cut out of the CALL.
			name:    "nested frame reverting",
			apply:   call(opLatencyRevertCaller, 10_000_000),
			ops:     map[OpCode]float64{CALL: 2},
			ranCode: true,
			txReads: 2,
		},
		{
			name:       "nested frame failing at an invalid jump",
			apply:      call(opLatencyBadJumpCaller, 10_000_000),
			ops:        map[OpCode]float64{CALL: 2},
			unrecorded: opLatencyForwardedGas - opLatencyBadJumpGas,
			ranCode:    true,
			txReads:    2,
		},
		{
			name:    "transaction reverting",
			apply:   fail(opLatencyReverter, 100_000, ErrExecutionReverted),
			ranCode: true,
			txReads: 2,
		},
		{
			name:          "delegate call out of gas",
			apply:         starve(opLatencyDelegateCaller, opLatencyCallSetupGas(DELEGATECALL)+50),
			callsOutOfGas: []OpLatencyStat{callOutOfGas(DELEGATECALL, 50)},
			ranCode:       true,
			txReads:       2,
		},
		{
			name:          "callcode out of gas",
			apply:         starve(opLatencyCodeCaller, opLatencyCallSetupGas(CALLCODE)+50),
			callsOutOfGas: []OpLatencyStat{callOutOfGas(CALLCODE, 50)},
			ranCode:       true,
			txReads:       2,
		},
		{
			name:          "call out of gas paying for memory",
			apply:         starve(opLatencyMemoryCaller, 10_000),
			callsOutOfGas: []OpLatencyStat{callOutOfGas(CALL, 10_000-opLatencyCallSetupGas(CALL))},
			ranCode:       true,
			txReads:       2,
		},
		{
			name:          "create out of gas",
			apply:         starve(opLatencyFactory, opLatencyFactorySetupGas+50),
			callsOutOfGas: []OpLatencyStat{callOutOfGas(CREATE, 50)},
			ranCode:       true,
			txReads:       2,
		},
		{
			name:          "create2 out of gas",
			apply:         starve(opLatencyCollidingFactory, 4*GasFastestStep+50),
			callsOutOfGas: []OpLatencyStat{callOutOfGas(CREATE2, 50)},
			ranCode:       true,
			txReads:       2,
		},
		{
			// The callee's CALL cannot pay for itself, and the precompile
			// passes the error on, wrapped: the call to it is out of gas, and
			// burns all the gas supplied to it but what its callee burned.
			name:  "precompile passing on the out-of-gas error of its callee",
			apply: starve(opLatencyPassingPrecompile, 1_000_000),
			precompiles: []OpLatencyPrecompileStat{{
				Address:  opLatencyPassingPrecompile,
				Gas:      1_000_000 - opLatencyCallSetupGas(CALL) - 50,
				OutOfGas: true,
				Count:    1,
				Mean:     spin + 2,
				Reads:    2,
			}},
			callsOutOfGas: []OpLatencyStat{callOutOfGas(CALL, 50)},
			ranCode:       true,
			txReads:       2,
		},
		{
			// The frame that fails, and telling how it failed, are cut out of
			// the precompile's run, which an instruction made.
			name:  "precompile passing on the out-of-gas error of its callee, called by an instruction",
			apply: call(opLatencyPassingCaller, 10_000_000),
			ops:   map[OpCode]float64{CALL: 2},
			precompiles: []OpLatencyPrecompileStat{{
				Address:  opLatencyPassingPrecompile,
				Gas:      opLatencyForwardedGas - opLatencyCallSetupGas(CALL) - 50,
				OutOfGas: true,
				Count:    1,
				Mean:     spin + 2,
				Reads:    2,
			}},
			callsOutOfGas: []OpLatencyStat{callOutOfGas(CALL, 50)},
			ranCode:       true,
			txReads:       2,
		},
		{
			// The precompile passes on the revert of the frame that it calls
			// back into, and so reverts: the rest of the gas goes back.
			name:        "precompile reverting, called by an instruction",
			apply:       call(opLatencyRevertingCaller, 10_000_000),
			ops:         map[OpCode]float64{CALL: 2},
			precompiles: []OpLatencyPrecompileStat{precompile(opLatencyRevertingPrecompile, opLatencyRevertingGas, spin, 2)},
			ranCode:     true,
			txReads:     2,
		},
		{
			name:        "precompile reverting, called by a transaction",
			apply:       fail(opLatencyRevertingPrecompile, 10_000_000, ErrExecutionReverted),
			precompiles: []OpLatencyPrecompileStat{precompile(opLatencyRevertingPrecompile, opLatencyRevertingGas, spin, 2)},
			ranCode:     true,
			txReads:     2,
		},
		{
			// The precompile passes on the error of the frame that it calls
			// back into, which burned all the gas it was given. Failing with
			// neither a revert nor running out of gas, the call to the
			// precompile burns the rest of the gas supplied to it.
			name:        "precompile failing, called by an instruction",
			apply:       call(opLatencyFailingCaller, 10_000_000),
			ops:         map[OpCode]float64{CALL: 2},
			precompiles: []OpLatencyPrecompileStat{precompile(opLatencyFailingPrecompile, opLatencyFailingGas, spin, 2)},
			unrecorded:  opLatencyForwardedGas - opLatencyFailingGas - opLatencyBadJumpGas,
			ranCode:     true,
			txReads:     2,
		},
		{
			name:        "precompile failing, called by a transaction",
			apply:       fail(opLatencyFailingPrecompile, 10_000_000, ErrInvalidJump),
			precompiles: []OpLatencyPrecompileStat{precompile(opLatencyFailingPrecompile, opLatencyFailingGas, spin, 2)},
			unrecorded:  10_000_000 - opLatencyFailingGas - opLatencyBadJumpGas,
			ranCode:     true,
			txReads:     2,
		},
		{
			// The first CREATE2 has its code deposit cut out of it. The second
			// burns all the gas but a 64th of what its frame has left.
			name:       "creation finding its address taken",
			apply:      call(opLatencyCollidingFactory, 10_000_000),
			ops:        map[OpCode]float64{CREATE2: 2},
			deposits:   []OpLatencyCodeDepositStat{deposit(0)},
			collisions: []OpLatencyStat{collision(CREATE2, params.Create2Gas+collidingLeft-collidingLeft/64)},
			ranCode:    true,
			txReads:    2,
		},
		{
			name:       "creation finding its address taken in a nested frame",
			apply:      call(opLatencyNestedFactoryCaller, 10_000_000),
			ops:        map[OpCode]float64{CALL: 2, CREATE2: 2},
			deposits:   []OpLatencyCodeDepositStat{deposit(0)},
			collisions: []OpLatencyStat{collision(CREATE2, params.Create2Gas+nestedLeft-nestedLeft/64)},
			ranCode:    true,
			txReads:    2,
		},
		{
			name:        "creation finding its address taken in a frame that a precompile runs",
			apply:       call(opLatencyFactoryPrecompile, 10_000_000),
			ops:         map[OpCode]float64{CREATE2: 2},
			precompiles: []OpLatencyPrecompileStat{precompile(opLatencyFactoryPrecompile, opLatencyFactoryGas, spin, 2)},
			deposits:    []OpLatencyCodeDepositStat{deposit(0)},
			collisions:  []OpLatencyStat{collision(CREATE2, params.Create2Gas+callbackLeft-callbackLeft/64)},
			ranCode:     true,
			txReads:     2,
		},
		{
			// The gas that the creation burns is recorded nowhere.
			name:       "transaction creating a contract at a taken address",
			apply:      collide,
			unrecorded: collisionGas,
			txReads:    1,
		},
		{
			// Nothing that the collision leaves behind may make the first
			// instruction of the call after it a collision.
			name: "code deposit by an instruction, after a transaction's creation found its address taken",
			apply: func(t *testing.T) uint64 {
				return collide(t) + call(opLatencyFactory, 10_000_000)(t)
			},
			ops:        map[OpCode]float64{CREATE: 3},
			deposits:   []OpLatencyCodeDepositStat{deposit(10 * params.CreateDataGas)},
			unrecorded: collisionGas,
			ranCode:    true,
			txReads:    2,
		},
		{
			// The CALL fails before it gives the callee anything, so it is
			// charged the whole value transfer: no stipend comes back. Its
			// frame then burns the rest of its gas.
			name: "call transferring value in a read-only context",
			apply: func(t *testing.T) uint64 {
				evm.StateDB.AddAddressToAccessList(opLatencyCallee)
				const gas = 100_000
				_, left, err := evm.StaticCall(sender, opLatencyValueCaller, nil, gas)
				require.ErrorIs(t, err, ErrWriteProtection)
				require.Zero(t, left)
				return gas
			},
			unrecorded: 100_000 - opLatencyCallSetupGas(CALL) - params.WarmStorageReadCostEIP2929 - params.CallValueTransferGas,
			ranCode:    true,
			txReads:    2,
		},
		{
			name: "call needing more gas than can be counted",
			apply: func(t *testing.T) uint64 {
				_, left, err := evm.Call(sender, opLatencyOverflowCaller, nil, 10_000, new(uint256.Int))
				require.ErrorIs(t, err, ErrGasUintOverflow)
				require.Zero(t, left)
				return 10_000
			},
			callsOutOfGas: []OpLatencyStat{callOutOfGas(CALL, 10_000-opLatencyCallSetupGas(CALL))},
			ranCode:       true,
			txReads:       2,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ResetOpLatencyStats()
			tx := evm.BeginOpLatencyTx()
			used := tt.apply(t)
			tx.End(21_000, 0)

			requireOpLatencyRows(t, []OpLatencyTxStat{{
				IntrinsicGas: 21_000,
				RanCode:      tt.ranCode,
				Count:        1,
				Mean:         tt.txReads,
				Reads:        tt.txReads,
			}}, OpLatencyTxStats())
			requireOpLatencyRows(t, tt.precompiles, OpLatencyPrecompileStats())
			requireOpLatencyRows(t, tt.deposits, OpLatencyCodeDepositStats())
			requireOpLatencyRows(t, tt.callsOutOfGas, OpLatencyCallOutOfGasStats())
			requireOpLatencyRows(t, tt.collisions, OpLatencyCreateCollisionStats())

			// Every unit of gas used is recorded exactly once.
			var gas uint64
			instructions := append(OpLatencyStats(), OpLatencyCallOutOfGasStats()...)
			for _, s := range append(instructions, OpLatencyCreateCollisionStats()...) {
				gas += s.Gas * s.Count
			}
			for _, s := range OpLatencyPrecompileStats() {
				gas += s.Gas * s.Count
			}
			for _, s := range OpLatencyCodeDepositStats() {
				gas += s.Gas * s.Count
			}
			require.Equal(t, used, gas+tt.unrecorded, "gas recorded")

			var jumpis uint64
			seen := make(map[OpCode]bool)
			for _, s := range OpLatencyStats() {
				reads, ok := tt.ops[s.Op]
				if !ok {
					reads = 1
				}
				require.Equalf(t, OpLatencyStat{Op: s.Op, Gas: s.Gas, Count: s.Count, Mean: reads, Reads: reads}, s, "%v at gas %d", s.Op, s.Gas)
				seen[s.Op] = true
				if s.Op == JUMPI {
					jumpis += s.Count
				}
			}
			for op := range tt.ops {
				require.Truef(t, seen[op], "%v recorded", op)
			}
			require.Equal(t, tt.jumpis, jumpis, "JUMPIs recorded")
		})
	}

	t.Run("nothing recorded while disabled", func(t *testing.T) {
		SetOpLatencyProfiling(false)
		ResetOpLatencyStats()
		call(opLatencyCallbackPrecompile, 10_000_000)(t)
		call(opLatencyStarvedCaller, 10_000_000)(t)
		starve(opLatencyCaller, opLatencyCallSetupGas(CALL)+50)(t)
		starve(opLatencyFactory, opLatencyFactorySetupGas+50)(t)
		call(opLatencyCollidingFactory, 10_000_000)(t)
		create(opLatencyInitCode)(t)
		collide(t)
		require.Empty(t, OpLatencyStats())
		require.Empty(t, OpLatencyPrecompileStats())
		require.Empty(t, OpLatencyCodeDepositStats())
		require.Empty(t, OpLatencyCallOutOfGasStats())
		require.Empty(t, OpLatencyCreateCollisionStats())
		require.False(t, evm.interpreter.opLatencyCollision, "a collision left for the next instruction")
	})
}
