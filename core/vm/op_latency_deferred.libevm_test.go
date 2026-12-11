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

	"github.com/ava-labs/libevm/params"
)

// Under deferred gas accounting, SSTORE, LOG and code deposits are recorded
// against the gas that they advance the scheduler clock by; see
// [EVM.SplitGasCost].
func TestOpLatencyDeferredGas(t *testing.T) {
	// SSTORE to a cold slot, then LOG0 of no data.
	code := append(append([]byte{}, testSStoreCode...), byte(PUSH1), 0, byte(PUSH1), 0, byte(LOG0), testStop)
	for _, tc := range []struct {
		deferral          bool
		sstoreGas, logGas uint64
	}{
		{false, testSStoreColdSetGas, params.LogGas},
		{true, testSStoreColdSetTopLevelGas, logClockGas(0, 0, 0)},
	} {
		opLatencyTestSetup(t)
		evm, caller, contractAddr := newDeferredSStoreTestEVM(t, code, tc.deferral)
		tx := evm.BeginOpLatencyTx()
		_, _, err := evm.Call(AccountRef(caller), contractAddr, nil, 100_000, uint256.NewInt(0))
		require.NoError(t, err)
		tx.End(0, 0)
		rows := evm.TakeOpLatencyTxRows()
		got := map[OpCode]uint64{}
		for _, s := range rows.Samples {
			if s.Row.Kind == OpLatencyInstructionRow {
				got[s.Row.Op] = s.Row.Gas
			}
		}
		require.Equalf(t, map[OpCode]uint64{PUSH1: GasFastestStep, SSTORE: tc.sstoreGas, LOG0: tc.logGas, STOP: 0}, got, "deferral %t", tc.deferral)
		rows.Release()
	}
}

func TestOpLatencyDeferredCodeDepositGas(t *testing.T) {
	const size = 1000
	for _, tc := range []struct {
		deferral bool
		want     uint64
	}{
		{false, size * params.CreateDataGas},
		{true, codeDepositClockGas(size)},
	} {
		opLatencyTestSetup(t)
		evm, caller, contractAddr := newDeferredSStoreTestEVM(t, testCreateCode(size), tc.deferral)
		tx := evm.BeginOpLatencyTx()
		_, _, err := evm.Call(AccountRef(caller), contractAddr, nil, 10_000_000, uint256.NewInt(0))
		require.NoError(t, err)
		tx.End(0, 0)
		rows := evm.TakeOpLatencyTxRows()
		var got []uint64
		for _, s := range rows.Samples {
			if s.Row.Kind == OpLatencyCodeDepositRow {
				got = append(got, s.Row.Gas)
			}
		}
		require.Equalf(t, []uint64{tc.want}, got, "deferral %t: code deposit rows' gas", tc.deferral)
		rows.Release()
	}
}
