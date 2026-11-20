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
	"sync"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/ava-labs/libevm/common"
	"github.com/ava-labs/libevm/core/rawdb"
	"github.com/ava-labs/libevm/core/state"
	"github.com/ava-labs/libevm/core/types"
	"github.com/ava-labs/libevm/params"
)

func TestOpLatencyMoments(t *testing.T) {
	t.Run("matches direct computation", func(t *testing.T) {
		samples := []uint64{2, 4, 4, 4, 5, 5, 7, 9}
		var m opLatencyMoments
		for _, s := range samples {
			m.add(s)
		}
		require.Equal(t, uint64(len(samples)), m.count)
		require.InDelta(t, 5.0, m.mean(), 1e-12)
		// Sum of squared deviations from the mean is 32, over n-1 = 7.
		require.InDelta(t, 32.0/7.0, m.variance(), 1e-12)
	})

	t.Run("fewer than two samples", func(t *testing.T) {
		var m opLatencyMoments
		require.Zero(t, m.mean())
		require.Zero(t, m.variance())
		m.add(42)
		require.InDelta(t, 42.0, m.mean(), 0)
		require.Zero(t, m.variance())
	})

	t.Run("small variance around a huge mean", func(t *testing.T) {
		// Floating-point sums of squares lose all precision here; the exact
		// integer moments must not. Squares also overflow 64 bits.
		const base = uint64(1) << 40
		var m opLatencyMoments
		for i := 0; i < 1_000_000; i++ {
			m.add(base + uint64(i%2))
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
			v := i * i * 1_000_003
			all.add(v)
			if i%3 == 0 {
				a.add(v)
			} else {
				b.add(v)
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
	opLatencyCallerCode = append(append([]byte{
		byte(PUSH1), 0, // return size
		byte(PUSH1), 0, // return offset
		byte(PUSH1), 0, // input size
		byte(PUSH1), 0, // input offset
		byte(PUSH1), 0, // value
		byte(PUSH20),
	}, opLatencyCallee.Bytes()...),
		byte(GAS),
		byte(CALL),
		byte(POP),
		byte(STOP),
	)
)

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
