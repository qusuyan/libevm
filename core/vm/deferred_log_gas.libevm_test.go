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
	"github.com/ava-labs/libevm/params"
)

// testLogCode returns code that emits a LOGn of size bytes from memory offset
// 0, with n topics, and how much gas the PUSHes before it cost.
func testLogCode(n int, size uint16) (code []byte, pushGas uint64) {
	for i := 0; i < n; i++ {
		code = append(code, 0x60, byte(0xa0+i)) // PUSH1 topic
	}
	code = append(code, 0x61, byte(size>>8), byte(size)) // PUSH2 size
	code = append(code, 0x60, 0x00)                      // PUSH1 0 (offset)
	code = append(code, byte(LOG0)+byte(n))
	return code, uint64(n+2) * testPush1Gas // PUSH2 costs what PUSH1 does
}

// testMemoryExpansionGas is what expanding empty memory to size bytes costs.
func testMemoryExpansionGas(size uint64) uint64 {
	words := toWordSize(size)
	return words*params.MemoryGas + words*words/params.QuadCoeffDiv
}

func TestSplitGasCostSplitsLogGas(t *testing.T) {
	for n := 0; n <= 4; n++ {
		for _, size := range []uint16{0, 1, 32, 33, 1024, 12928} {
			t.Run(fmt.Sprintf("LOG%d/%d bytes", n, size), func(t *testing.T) {
				logCode, pushGas := testLogCode(n, size)
				code := append(logCode, testStop)

				plain, plainCaller, plainContract := newDeferredSStoreTestEVM(t, code, false)
				want := runDeferredSStoreCall(t, plain, plainCaller, plainContract, 1_000_000)
				require.NoError(t, want.err)
				require.Equal(t, want.consensusGas, want.topLevelGas, "without deferral the scheduler clock mirrors consensus gas")
				require.Zero(t, want.deferredGas)

				evm, caller, contractAddr := newDeferredSStoreTestEVM(t, code, true)
				got := runDeferredSStoreCall(t, evm, caller, contractAddr, 1_000_000)
				require.NoError(t, got.err)

				memGas := testMemoryExpansionGas(uint64(size))
				wantPrice := memGas + params.LogGas + uint64(n)*params.LogTopicGas + uint64(size)*params.LogDataGas
				wantClock := memGas + logClockBaseGas + uint64(n)*logClockTopicGas + toWordSize(uint64(size))*logClockDataWordGas

				require.Equal(t, want.consensusGas, got.consensusGas, "consensus gas must not depend on deferral")
				require.Equal(t, pushGas+wantPrice, got.consensusGas)
				require.Equal(t, pushGas+wantClock, got.topLevelGas, "the clock advances by the LOG's clock gas only")
				require.Equal(t, wantPrice-wantClock, got.deferredGas, "the rest of the LOG's gas is deferred")
				require.Equal(t, want.topLevelGas, got.topLevelGas+got.deferredGas)
			})
		}
	}
}

// Only the memory expansion that a LOG itself causes is clock gas: memory that
// is already expanded costs nothing again.
func TestSplitGasCostLogOverExpandedMemory(t *testing.T) {
	const size = 1024
	// PUSH1 1, PUSH2 size, MSTORE: expands memory past the bytes the LOG reads.
	code := []byte{0x60, 0x01, 0x61, size >> 8, size & 0xff, byte(MSTORE)}
	logCode, pushGas := testLogCode(1, size)
	code = append(append(code, logCode...), testStop)

	evm, caller, contractAddr := newDeferredSStoreTestEVM(t, code, true)
	got := runDeferredSStoreCall(t, evm, caller, contractAddr, 1_000_000)
	require.NoError(t, got.err)

	mstoreGas := 2*testPush1Gas + GasFastestStep + testMemoryExpansionGas(size+32)
	wantClock := uint64(logClockBaseGas + logClockTopicGas + size/32*logClockDataWordGas)
	wantPrice := params.LogGas + params.LogTopicGas + size*params.LogDataGas
	require.Equal(t, mstoreGas+pushGas+wantPrice, got.consensusGas)
	require.Equal(t, mstoreGas+pushGas+wantClock, got.topLevelGas)
	require.Equal(t, wantPrice-wantClock, got.deferredGas)
}

// A LOG inside a static call is charged before it is rejected as a write, so
// it defers its gas like any other, and the totals still add up.
func TestSplitGasCostLogInStaticCall(t *testing.T) {
	child := common.HexToAddress("0x1234")
	logCode, _ := testLogCode(2, 64)
	childCode := append(logCode, testStop)
	// STATICCALL child with 0xffff gas and no arguments or return data.
	code := append([]byte{0x60, 0x00, 0x60, 0x00, 0x60, 0x00, 0x60, 0x00, 0x73}, child.Bytes()...)
	code = append(code, 0x61, 0xff, 0xff, 0xfa, testStop)

	run := func(deferral bool) deferredSStoreRun {
		evm, caller, contractAddr := newDeferredSStoreTestEVM(t, code, deferral)
		evm.StateDB.CreateAccount(child)
		evm.StateDB.SetCode(child, childCode)
		got := runDeferredSStoreCall(t, evm, caller, contractAddr, 200_000)
		require.NoError(t, got.err, "the failure of the static call must not propagate")
		return got
	}
	want, got := run(false), run(true)

	memGas := testMemoryExpansionGas(64)
	wantPrice := memGas + params.LogGas + 2*params.LogTopicGas + 64*params.LogDataGas
	wantClock := memGas + logClockBaseGas + 2*logClockTopicGas + 2*logClockDataWordGas
	require.Equal(t, want.consensusGas, got.consensusGas)
	require.Equal(t, wantPrice-wantClock, got.deferredGas)
	require.Equal(t, want.topLevelGas, got.topLevelGas+got.deferredGas)
}

// A LOG that the contract cannot afford is never charged, so it defers
// nothing: the failing frame burns all of its gas on the scheduler clock.
func TestSplitGasCostLogOutOfGas(t *testing.T) {
	logCode, pushGas := testLogCode(1, 32)
	evm, caller, contractAddr := newDeferredSStoreTestEVM(t, append(logCode, testStop), true)

	gasLimit := pushGas + params.LogGas // short of the topic and the data
	run := runDeferredSStoreCall(t, evm, caller, contractAddr, gasLimit)
	require.ErrorIs(t, run.err, ErrOutOfGas)
	require.Equal(t, gasLimit, run.consensusGas)
	require.Equal(t, gasLimit, run.topLevelGas)
	require.Zero(t, run.deferredGas)
}

// SSTOREs and LOGs in the same frame each defer their own share, and a
// dynamic-gas opcode between them that reports no clock gas is not mistaken
// for either.
func TestSplitGasCostMixesSStoreAndLog(t *testing.T) {
	logCode, _ := testLogCode(3, 32)
	code := append([]byte{}, testSStoreCode...)
	code = append(code, logCode...)
	code = append(code, 0x60, 0x07, 0x54, 0x50) // PUSH1 7, SLOAD, POP: dynamic gas, no clock gas
	code = append(code, testStop)

	plain, plainCaller, plainContract := newDeferredSStoreTestEVM(t, code, false)
	want := runDeferredSStoreCall(t, plain, plainCaller, plainContract, 100_000)
	require.NoError(t, want.err)

	evm, caller, contractAddr := newDeferredSStoreTestEVM(t, code, true)
	got := runDeferredSStoreCall(t, evm, caller, contractAddr, 100_000)
	require.NoError(t, got.err)

	logPrice := testMemoryExpansionGas(32) + params.LogGas + 3*params.LogTopicGas + 32*params.LogDataGas
	logClock := testMemoryExpansionGas(32) + logClockBaseGas + 3*logClockTopicGas + logClockDataWordGas
	require.Equal(t, want.consensusGas, got.consensusGas)
	require.Equal(t, testSStoreColdSetDeferredGas+logPrice-logClock, got.deferredGas)
	require.Equal(t, want.topLevelGas, got.topLevelGas+got.deferredGas)
}
