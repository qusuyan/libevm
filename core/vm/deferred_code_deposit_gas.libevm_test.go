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
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ava-labs/libevm/common"
	"github.com/ava-labs/libevm/crypto"
	"github.com/ava-labs/libevm/params"
)

// testCreateCode returns code that CREATEs a contract whose init code returns
// size bytes of zeroed memory as the contract's code, then stops.
func testCreateCode(size uint16) []byte {
	// The init code: PUSH2 size, PUSH1 0, RETURN.
	initCode := []byte{byte(PUSH2), byte(size >> 8), byte(size), byte(PUSH1), 0, byte(RETURN)}
	// PUSH6 initCode, PUSH1 0, MSTORE: the init code ends memory's first word.
	code := append([]byte{byte(PUSH6)}, initCode...)
	code = append(code, byte(PUSH1), 0, byte(MSTORE))
	// CREATE with no value from the init code: PUSH1 len, PUSH1 offset, PUSH1 0.
	code = append(code, byte(PUSH1), byte(len(initCode)), byte(PUSH1), byte(32-len(initCode)), byte(PUSH1), 0, byte(CREATE))
	return append(code, byte(POP), testStop)
}

func TestCodeDepositClockGas(t *testing.T) {
	for size, want := range map[uint64]uint64{
		0:    0,
		1:    2, // 1.2, rounded up
		5:    6,
		6:    8, // 7.2, rounded up
		1000: 1200,
	} {
		require.Equalf(t, want, codeDepositClockGas(size), "%d bytes", size)
		require.LessOrEqualf(t, codeDepositClockGas(size), size*params.CreateDataGas, "%d bytes: clock gas above the price", size)
	}
}

// The code that a CREATE deposits advances the clock by 0.6% of its price; the
// rest is deferred.
func TestSplitGasCostSplitsCodeDepositGas(t *testing.T) {
	for _, size := range []uint16{0, 1, 33, 1000, 24576} {
		t.Run(fmt.Sprintf("%d bytes", size), func(t *testing.T) {
			code := testCreateCode(size)

			plain, plainCaller, plainContract := newDeferredSStoreTestEVM(t, code, false)
			want := runDeferredSStoreCall(t, plain, plainCaller, plainContract, 10_000_000)
			require.NoError(t, want.err)
			require.Equal(t, want.consensusGas, want.topLevelGas, "without deferral the scheduler clock mirrors consensus gas")

			evm, caller, contractAddr := newDeferredSStoreTestEVM(t, code, true)
			got := runDeferredSStoreCall(t, evm, caller, contractAddr, 10_000_000)
			require.NoError(t, got.err)
			require.Equal(t, int(size), evm.StateDB.GetCodeSize(crypto.CreateAddress(contractAddr, 0)), "the code must have been deposited")

			price := uint64(size) * params.CreateDataGas
			require.Equal(t, want.consensusGas, got.consensusGas, "consensus gas must not depend on deferral")
			require.Equal(t, price-codeDepositClockGas(uint64(size)), got.deferredGas, "all but the deposit's clock gas is deferred")
			require.Equal(t, want.topLevelGas, got.topLevelGas+got.deferredGas)
		})
	}
}

// A code deposit that the creating frame cannot afford is never charged, so it
// defers nothing: the frame burns all of its gas on the scheduler clock, as it
// does without deferral.
func TestSplitGasCostCodeDepositOutOfGas(t *testing.T) {
	// 24,576 bytes of code cost 4,915,200 gas to deposit, more than the
	// creating frame gets of the gas limit.
	code := testCreateCode(24576)

	plain, plainCaller, plainContract := newDeferredSStoreTestEVM(t, code, false)
	want := runDeferredSStoreCall(t, plain, plainCaller, plainContract, 1_000_000)
	require.NoError(t, want.err, "the failure of the CREATE must not propagate")

	evm, caller, contractAddr := newDeferredSStoreTestEVM(t, code, true)
	got := runDeferredSStoreCall(t, evm, caller, contractAddr, 1_000_000)
	require.NoError(t, got.err)

	require.Equal(t, want.consensusGas, got.consensusGas)
	require.Zero(t, got.deferredGas)
	require.Equal(t, want.topLevelGas, got.topLevelGas)
}

func TestConsumeSplitTopLevelGas(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		deferral                   bool
		gas, clock                 uint64
		wantTopLevel, wantDeferred uint64
	}{
		{name: "no deferral", deferral: false, gas: 21_000, clock: 4_500, wantTopLevel: 21_000},
		{name: "deferral", deferral: true, gas: 21_000, clock: 4_500, wantTopLevel: 4_500, wantDeferred: 16_500},
		{name: "clock above the gas", deferral: true, gas: 1_000, clock: 4_500, wantTopLevel: 1_000},
		{name: "all deferred", deferral: true, gas: 1_000, clock: 0, wantDeferred: 1_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evm, _, _ := newDeferredSStoreTestEVM(t, []byte{testStop}, tc.deferral)
			require.Equal(t, tc.deferral, evm.SplitsGasCost())
			evm.ConsumeSplitTopLevelGas(tc.gas, tc.clock)
			require.Equal(t, tc.wantTopLevel, evm.TopLevelGasConsumed(), "the clock is advanced at once, for peers to see")
			require.Equal(t, tc.wantDeferred, evm.DeferredTopLevelGas())
		})
	}
}

func TestIsPrecompile(t *testing.T) {
	evm, caller, contractAddr := newDeferredSStoreTestEVM(t, []byte{testStop}, false)
	require.True(t, evm.IsPrecompile(common.BytesToAddress([]byte{1})), "ecrecover")
	require.False(t, evm.IsPrecompile(contractAddr), "a contract")
	require.False(t, evm.IsPrecompile(caller), "an account without code")
}
