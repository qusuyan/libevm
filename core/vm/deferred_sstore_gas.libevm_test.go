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
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/ava-labs/libevm/common"
	"github.com/ava-labs/libevm/params"
)

const (
	testPush1Gas = uint64(3)
	// What an SLOAD of a warm slot costs.
	testWarmAccessGas = params.WarmStorageReadCostEIP2929
	// What an SSTORE or SLOAD is charged for accessing a cold slot.
	testColdAccessGas = params.ColdSloadCostEIP2929
	// How far an SSTORE advances the scheduler clock under deferral unless its
	// price is less: three times what an SLOAD of the slot costs, if the slot
	// is cold and if it is warm.
	testSStoreColdClockGas = 3 * testColdAccessGas
	testSStoreWarmClockGas = 3 * testWarmAccessGas
	// Setting an empty slot to a non-zero value, if the slot is warm and if it
	// is cold.
	testSStoreSetGas     = params.SstoreSetGasEIP2200
	testSStoreColdSetGas = testSStoreSetGas + testColdAccessGas
	// Writing a warm slot's current value back to it.
	testSStoreNoopGas = params.WarmStorageReadCostEIP2929

	// How the price of setting an empty slot splits under deferral. The clock
	// advances as for three SLOADs of the slot, cold or warm as the slot is.
	// The rest is deferred.
	testSStoreColdSetTopLevelGas = testSStoreColdClockGas
	testSStoreColdSetDeferredGas = testSStoreColdSetGas - testSStoreColdClockGas
	testSStoreWarmSetDeferredGas = testSStoreSetGas - testSStoreWarmClockGas
)

var (
	// PUSH1 1, PUSH1 0, SSTORE: sets storage[0] = 1.
	testSStoreCode = []byte{0x60, 0x01, 0x60, 0x00, 0x55}
	testStop       = byte(0x00)
)

// deferredSStoreRun is what one top-level call changed.
type deferredSStoreRun struct {
	consensusGas uint64 // gas the caller paid for
	topLevelGas  uint64 // advance of TopLevelGasConsumed
	deferredGas  uint64 // advance of DeferredTopLevelGas
	err          error
}

func runDeferredSStoreCall(t *testing.T, evm *EVM, caller, contractAddr common.Address, gasLimit uint64) deferredSStoreRun {
	t.Helper()
	return runDeferredSStoreCallWithInput(t, evm, caller, contractAddr, nil, gasLimit)
}

func runDeferredSStoreCallWithInput(t *testing.T, evm *EVM, caller, contractAddr common.Address, input []byte, gasLimit uint64) deferredSStoreRun {
	t.Helper()
	startTopLevel, startDeferred := evm.TopLevelGasConsumed(), evm.DeferredTopLevelGas()
	_, leftOverGas, err := evm.Call(AccountRef(caller), contractAddr, input, gasLimit, uint256.NewInt(0))
	return deferredSStoreRun{
		consensusGas: gasLimit - leftOverGas,
		topLevelGas:  evm.TopLevelGasConsumed() - startTopLevel,
		deferredGas:  evm.DeferredTopLevelGas() - startDeferred,
		err:          err,
	}
}

// newDeferredSStoreTestEVM returns an EVM for a contract with the given code,
// with gas cost splitting (see [EVM.SplitGasCost]) enabled if deferral is true.
func newDeferredSStoreTestEVM(t *testing.T, code []byte, deferral bool) (*EVM, common.Address, common.Address) {
	t.Helper()
	statedb, evm, caller, contractAddr := newTestEVMWithCode(t, code, nil)
	// As a transaction would, before any SSTORE: EIP-2929 requires it.
	statedb.AddAddressToAccessList(caller)
	statedb.AddAddressToAccessList(contractAddr)
	if deferral {
		evm.SplitGasCost()
	}
	return evm, caller, contractAddr
}

func TestSplitGasCostIsOffByDefault(t *testing.T) {
	evm, caller, contractAddr := newDeferredSStoreTestEVM(t, append(testSStoreCode, testStop), false)

	run := runDeferredSStoreCall(t, evm, caller, contractAddr, 100_000)
	require.NoError(t, run.err)
	require.Equal(t, 2*testPush1Gas+testSStoreColdSetGas, run.consensusGas)
	require.Equal(t, run.consensusGas, run.topLevelGas, "without deferral the scheduler clock mirrors consensus gas")
	require.Zero(t, run.deferredGas)
	require.Zero(t, evm.DeferredTopLevelGas())
}

func TestSplitGasCostSplitsSStoreGas(t *testing.T) {
	evm, caller, contractAddr := newDeferredSStoreTestEVM(t, append(testSStoreCode, testStop), true)

	run := runDeferredSStoreCall(t, evm, caller, contractAddr, 100_000)
	require.NoError(t, run.err)
	require.Equal(t, 2*testPush1Gas+testSStoreColdSetGas, run.consensusGas, "the contract still pays for the SSTORE in full")
	require.Equal(t, 2*testPush1Gas+testSStoreColdSetTopLevelGas, run.topLevelGas, "an SSTORE to a cold slot advances the scheduler clock by three cold SLOADs only")
	require.Equal(t, testSStoreColdSetDeferredGas, run.deferredGas, "the rest of the SSTORE's gas is deferred")
}

// An SSTORE advances the clock as three SLOADs of the same slot would: by
// three times the cold access charge if the slot is cold, and by three times
// the price of a warm read if it is warm. An SSTORE whose price is less than
// that advances the clock by its price and defers nothing.
func TestSplitGasCostAdvancesClockAsThreeSLoadsWould(t *testing.T) {
	const pop = GasQuickStep
	for name, tc := range map[string]struct {
		code         []byte
		wantTopLevel uint64
		wantDeferred uint64
	}{
		"cold slot": {
			code:         testSStoreCode,
			wantTopLevel: 2*testPush1Gas + testSStoreColdClockGas,
			wantDeferred: testSStoreColdSetDeferredGas,
		},
		"slot warmed by an SLOAD": {
			// PUSH1 0, SLOAD, POP, then the SSTORE. The SLOAD pays for the access.
			code:         append([]byte{0x60, 0x00, 0x54, 0x50}, testSStoreCode...),
			wantTopLevel: 3*testPush1Gas + pop + testColdAccessGas + testSStoreWarmClockGas,
			wantDeferred: testSStoreWarmSetDeferredGas,
		},
		"cold slot, value unchanged": {
			// PUSH1 0, PUSH1 0, SSTORE: writes the value the empty slot already
			// has, which beyond the access costs what a warm read does: less in
			// all than three cold SLOADs.
			code:         []byte{0x60, 0x00, 0x60, 0x00, 0x55},
			wantTopLevel: 2*testPush1Gas + testColdAccessGas + testSStoreNoopGas,
			wantDeferred: 0,
		},
		"warm slot, value unchanged": {
			// PUSH1 0, SLOAD, POP, then PUSH1 0, PUSH1 0, SSTORE: costs what a
			// warm read does, less than three of them.
			code:         []byte{0x60, 0x00, 0x54, 0x50, 0x60, 0x00, 0x60, 0x00, 0x55},
			wantTopLevel: 3*testPush1Gas + pop + testColdAccessGas + testSStoreNoopGas,
			wantDeferred: 0,
		},
		"warm slot after a cold one": {
			// PUSH1 1, SLOAD, POP warms slot 1. Then the SSTORE to slot 0, which
			// is cold, and PUSH1 1, PUSH1 1, SSTORE to slot 1, which must not be
			// taken for cold because the SSTORE before it was.
			code:         append(append([]byte{0x60, 0x01, 0x54, 0x50}, testSStoreCode...), 0x60, 0x01, 0x60, 0x01, 0x55),
			wantTopLevel: 5*testPush1Gas + pop + testColdAccessGas + testSStoreColdClockGas + testSStoreWarmClockGas,
			wantDeferred: testSStoreColdSetDeferredGas + testSStoreWarmSetDeferredGas,
		},
	} {
		t.Run(name, func(t *testing.T) {
			code := append(append([]byte{}, tc.code...), testStop)
			plain, plainCaller, plainContract := newDeferredSStoreTestEVM(t, code, false)
			want := runDeferredSStoreCall(t, plain, plainCaller, plainContract, 100_000)
			require.NoError(t, want.err)

			evm, caller, contractAddr := newDeferredSStoreTestEVM(t, code, true)
			got := runDeferredSStoreCall(t, evm, caller, contractAddr, 100_000)
			require.NoError(t, got.err)

			require.Equal(t, want.consensusGas, got.consensusGas)
			require.Equal(t, tc.wantTopLevel, got.topLevelGas)
			require.Equal(t, tc.wantDeferred, got.deferredGas)
			require.Equal(t, want.topLevelGas, got.topLevelGas+got.deferredGas)
		})
	}
}

// Deferral must not change what a transaction costs, only how the cost is
// split between the two counters.
func TestSplitGasCostPreservesConsensusGas(t *testing.T) {
	// Two SSTOREs of different prices, a cold SLOAD, and plain opcodes.
	code := append([]byte{}, testSStoreCode...)
	code = append(code, testSStoreCode...)                // no-op write of the same value
	code = append(code, 0x60, 0x07, 0x54, 0x50, testStop) // PUSH1 7, SLOAD, POP, STOP

	plain, plainCaller, plainContract := newDeferredSStoreTestEVM(t, code, false)
	want := runDeferredSStoreCall(t, plain, plainCaller, plainContract, 100_000)
	require.NoError(t, want.err)

	evm, caller, contractAddr := newDeferredSStoreTestEVM(t, code, true)
	got := runDeferredSStoreCall(t, evm, caller, contractAddr, 100_000)
	require.NoError(t, got.err)

	require.Equal(t, want.consensusGas, got.consensusGas, "consensus gas must not depend on deferral")
	require.Equal(t, want.topLevelGas, got.topLevelGas+got.deferredGas, "the two counters together must advance as the clock alone did")
	// Only the SSTOREs are affected: the cold SLOAD still counts in full.
	require.Equal(t, testSStoreColdSetDeferredGas, got.deferredGas)
	const otherGas = 5*testPush1Gas + testColdAccessGas + GasQuickStep // five PUSH1s, the SLOAD and the POP
	require.Equal(t, otherGas+testSStoreColdSetTopLevelGas+testSStoreNoopGas, got.topLevelGas)
}

func TestSplitGasCostAccumulatesAcrossRunsAndReset(t *testing.T) {
	// PUSH1 1, PUSH1 0, CALLDATALOAD, SSTORE, STOP: sets the slot named by the
	// input to 1, so that every run can set a slot that is still cold and empty.
	code := []byte{0x60, 0x01, 0x60, 0x00, 0x35, 0x55, testStop}
	evm, caller, contractAddr := newDeferredSStoreTestEVM(t, code, true)
	slot := func(n byte) []byte { return common.BytesToHash([]byte{n}).Bytes() }
	const wantDeferred = testSStoreColdSetDeferredGas

	first := runDeferredSStoreCallWithInput(t, evm, caller, contractAddr, slot(1), 100_000)
	require.NoError(t, first.err)
	require.Equal(t, wantDeferred, first.deferredGas)

	evm.Reset(TxContext{}, evm.StateDB)
	require.Equal(t, wantDeferred, evm.DeferredTopLevelGas(), "Reset must not discard deferred gas")

	second := runDeferredSStoreCallWithInput(t, evm, caller, contractAddr, slot(2), 100_000)
	require.NoError(t, second.err)
	require.Equal(t, wantDeferred, second.deferredGas)
	require.Equal(t, 2*wantDeferred, evm.DeferredTopLevelGas(), "deferred gas must accumulate across runs")
}

// Gas spent on an SSTORE is not returned when the frame reverts, so it stays
// deferred.
func TestSplitGasCostSurvivesRevert(t *testing.T) {
	// SSTORE, then PUSH1 0, PUSH1 0, REVERT.
	code := append(append([]byte{}, testSStoreCode...), 0x60, 0x00, 0x60, 0x00, 0xfd)
	evm, caller, contractAddr := newDeferredSStoreTestEVM(t, code, true)

	run := runDeferredSStoreCall(t, evm, caller, contractAddr, 100_000)
	require.ErrorIs(t, run.err, ErrExecutionReverted)
	require.Equal(t, 4*testPush1Gas+testSStoreColdSetGas, run.consensusGas)
	require.Equal(t, testSStoreColdSetDeferredGas, run.deferredGas)
	require.Equal(t, run.consensusGas, run.topLevelGas+run.deferredGas)
}

// An SSTORE that is never charged defers nothing: the failing frame burns all
// of its gas on the scheduler clock, as it does without deferral.
func TestSplitGasCostOutOfGas(t *testing.T) {
	for name, gasLimit := range map[string]uint64{
		// Short of the SSTORE's price by the two PUSH1s.
		"cannot afford the SSTORE": testSStoreColdSetGas,
		// Enough to reach the SSTORE with exactly the reentrancy sentry's gas
		// left, which is too little for an SSTORE to be allowed at all.
		"too little gas for the reentrancy sentry": 2*testPush1Gas + params.SstoreSentryGasEIP2200,
	} {
		t.Run(name, func(t *testing.T) {
			evm, caller, contractAddr := newDeferredSStoreTestEVM(t, append(testSStoreCode, testStop), true)

			run := runDeferredSStoreCall(t, evm, caller, contractAddr, gasLimit)
			require.ErrorIs(t, run.err, ErrOutOfGas)
			require.Equal(t, gasLimit, run.consensusGas)
			require.Equal(t, gasLimit, run.topLevelGas)
			require.Zero(t, run.deferredGas)
		})
	}
}

// An SSTORE inside a static call is charged before it is rejected as a write,
// so it defers its gas like any other, and the totals still add up.
func TestSplitGasCostInStaticCall(t *testing.T) {
	child := common.HexToAddress("0x1234")
	childCode := append(append([]byte{}, testSStoreCode...), testStop)
	// STATICCALL child with 0xffff gas and no arguments or return data.
	code := append([]byte{0x60, 0x00, 0x60, 0x00, 0x60, 0x00, 0x60, 0x00, 0x73}, child.Bytes()...)
	code = append(code, 0x61, 0xff, 0xff, 0xfa, testStop)

	run := func(deferral bool) deferredSStoreRun {
		evm, caller, contractAddr := newDeferredSStoreTestEVM(t, code, deferral)
		evm.StateDB.CreateAccount(child)
		evm.StateDB.SetCode(child, childCode)
		got := runDeferredSStoreCall(t, evm, caller, contractAddr, 200_000)
		require.NoError(t, got.err, "the failure of the static call must not propagate")
		require.Zero(t, evm.StateDB.GetState(child, common.Hash{}).Big().Sign(), "the SSTORE must not have written")
		return got
	}
	want, got := run(false), run(true)

	require.Equal(t, want.consensusGas, got.consensusGas)
	require.Equal(t, testSStoreColdSetDeferredGas, got.deferredGas)
	require.Equal(t, want.topLevelGas, got.topLevelGas+got.deferredGas)
}

func TestSplitGasCostInNestedCall(t *testing.T) {
	child := common.HexToAddress("0x1234")
	childCode := append(append([]byte{}, testSStoreCode...), testStop)
	// CALL child with 0xffff gas and no value, arguments or return data.
	code := append([]byte{0x60, 0x00, 0x60, 0x00, 0x60, 0x00, 0x60, 0x00, 0x60, 0x00, 0x73}, child.Bytes()...)
	code = append(code, 0x61, 0xff, 0xff, 0xf1, testStop)

	run := func(deferral bool) deferredSStoreRun {
		evm, caller, contractAddr := newDeferredSStoreTestEVM(t, code, deferral)
		evm.StateDB.CreateAccount(child)
		evm.StateDB.SetCode(child, childCode)
		got := runDeferredSStoreCall(t, evm, caller, contractAddr, 200_000)
		require.NoError(t, got.err)
		return got
	}
	want, got := run(false), run(true)

	require.Equal(t, want.consensusGas, got.consensusGas)
	require.Equal(t, testSStoreColdSetDeferredGas, got.deferredGas, "an SSTORE in a nested frame is deferred too")
	require.Equal(t, want.topLevelGas, got.topLevelGas+got.deferredGas)
}

// Deferral replaces the scheduler-accounting charge that
// AlignSchedulerGasWithExecutionTime selects for SSTORE: the clock advances as
// deferral says, and never by the SSTORE's scheduler-accounting gas.
func TestSplitGasCostTakesPrecedenceOverSchedulerGasAlignment(t *testing.T) {
	withAlignSchedulerGas(t)
	// A cold set, then a no-op write of the same value, which costs less than
	// the scheduler-accounting gas that the knob alone would charge for it.
	code := append([]byte{}, testSStoreCode...)
	code = append(code, testSStoreCode...)
	code = append(code, testStop)
	evm, caller, contractAddr := newDeferredSStoreTestEVM(t, code, true)

	run := runDeferredSStoreCall(t, evm, caller, contractAddr, 100_000)
	require.NoError(t, run.err)
	require.Equal(t, 4*testPush1Gas+testSStoreColdSetGas+testSStoreNoopGas, run.consensusGas)
	require.Equal(t, 4*testPush1Gas+testSStoreColdSetTopLevelGas+testSStoreNoopGas, run.topLevelGas)
	require.Equal(t, testSStoreColdSetDeferredGas, run.deferredGas)
	require.Equal(t, run.consensusGas, run.topLevelGas+run.deferredGas, "the two counters must add up to the full price whatever the knob says")
}

// Of the state-write opcodes, only SSTORE defers gas (LOGs do too, but they
// are not state-write opcodes in this sense, and so does a CREATE's code
// deposit, but the init code here deposits none). The others must keep their
// accounting, whether or not AlignSchedulerGasWithExecutionTime, which accounts
// for them specially, is on.
func TestSplitGasCostLeavesOtherWriteOpcodesAlone(t *testing.T) {
	// SSTORE, then PUSH2 4096, PUSH1 0, PUSH1 0, CREATE, POP, STOP: creates a
	// contract from 4096 bytes of memory, which are zero and so an init code of
	// STOPs. Expanding memory for them gives the CREATE dynamic gas of its own,
	// more than an SSTORE advances the clock by, so that deferring it would show.
	code := append(append([]byte{}, testSStoreCode...), 0x61, 0x10, 0x00, 0x60, 0x00, 0x60, 0x00, 0xf0, 0x50, testStop)

	run := func(t *testing.T, deferral bool) deferredSStoreRun {
		t.Helper()
		evm, caller, contractAddr := newDeferredSStoreTestEVM(t, code, deferral)
		got := runDeferredSStoreCall(t, evm, caller, contractAddr, 200_000)
		require.NoError(t, got.err)
		return got
	}

	t.Run("alignment off", func(t *testing.T) {
		want, got := run(t, false), run(t, true)
		require.Equal(t, want.consensusGas, got.consensusGas)
		require.Equal(t, testSStoreColdSetDeferredGas, got.deferredGas, "only the SSTORE may defer gas")
		require.Equal(t, want.topLevelGas, got.topLevelGas+got.deferredGas)
	})

	t.Run("alignment on", func(t *testing.T) {
		withAlignSchedulerGas(t)
		want, got := run(t, false), run(t, true)
		require.Equal(t, want.consensusGas, got.consensusGas)
		require.Equal(t, testSStoreColdSetDeferredGas, got.deferredGas, "only the SSTORE may defer gas")
		// Without deferral the SSTORE advances the clock by its scheduler-accounting
		// gas. Nothing else about the clock may differ, the CREATE included.
		const sstoreSchedulerGas = 4 * params.WarmStorageReadCostEIP2929
		require.Equal(t, want.topLevelGas-sstoreSchedulerGas+testSStoreColdSetTopLevelGas, got.topLevelGas)
	})
}

// Before Berlin (EIP-2929) no slot counts as cold, so every SSTORE advances the
// clock by three times the price of a warm read and defers the rest. The SSTORE gas
// functions of those forks report it themselves; this pins that they do.
func TestSplitGasCostPreBerlinSStore(t *testing.T) {
	preBerlin := func(mutate func(*params.ChainConfig)) *params.ChainConfig {
		c := *params.TestChainConfig
		c.BerlinBlock, c.LondonBlock, c.ArrowGlacierBlock, c.GrayGlacierBlock = nil, nil, nil, nil
		mutate(&c)
		return &c
	}
	for name, tc := range map[string]struct {
		config   *params.ChainConfig
		setGas   uint64 // price of setting an empty slot on this fork
		istanbul bool   // whether the fork is Istanbul, not Petersburg
	}{
		"Istanbul": {
			config:   preBerlin(func(*params.ChainConfig) {}),
			setGas:   params.SstoreSetGasEIP2200,
			istanbul: true,
		},
		"Petersburg": {
			config:   preBerlin(func(c *params.ChainConfig) { c.IstanbulBlock, c.MuirGlacierBlock = nil, nil }),
			setGas:   params.SstoreSetGas,
			istanbul: false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			code := append(append([]byte{}, testSStoreCode...), testStop)
			run := func(deferral bool) deferredSStoreRun {
				statedb, base, caller, contractAddr := newTestEVMWithCode(t, code, nil)
				evm := NewEVM(base.Context, TxContext{}, statedb, tc.config, Config{})
				require.False(t, evm.chainRules.IsBerlin)
				// Both forks charge the same to set a slot, so pin which SSTORE gas
				// function runs: gasSStoreEIP2200 on Istanbul, gasSStore before it.
				require.Equal(t, tc.istanbul, evm.chainRules.IsIstanbul)
				if deferral {
					evm.SplitGasCost()
				}
				return runDeferredSStoreCall(t, evm, caller, contractAddr, 100_000)
			}
			want, got := run(false), run(true)
			require.NoError(t, want.err)
			require.NoError(t, got.err)

			require.Equal(t, 2*testPush1Gas+tc.setGas, want.consensusGas)
			require.Equal(t, want.consensusGas, got.consensusGas, "consensus gas must not depend on deferral")
			require.Equal(t, 2*testPush1Gas+testSStoreWarmClockGas, got.topLevelGas, "the SSTORE advances the clock by three warm reads")
			require.Equal(t, tc.setGas-testSStoreWarmClockGas, got.deferredGas, "the rest of the SSTORE's gas is deferred")
			require.Equal(t, want.topLevelGas, got.topLevelGas+got.deferredGas)
		})
	}
}
