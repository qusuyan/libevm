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

import "github.com/ava-labs/libevm/params"

// Clock gas is the part of an opcode's dynamic gas that pays for work done
// while it executes, as against work its price pays for that happens outside
// execution. Under deferred gas accounting it is all that the opcode advances
// the scheduler clock by; see [EVM.SplitGasCost].

// sstoreClockSLoads is how many SLOADs of the same slot an SSTORE takes as
// long as during execution: per-opcode latencies measured while replaying
// mainnet blocks put an SSTORE at 1.8 to 3.6 times an SLOAD of a slot that is
// as cold or as warm, depending on what it writes.
const sstoreClockSLoads = 3

// sstoreClockGas returns the clock gas of an SSTORE that is charged
// coldAccessGas for accessing a cold slot (zero if the slot is warm):
// sstoreClockSLoads times what an SLOAD of the same slot would cost. That can
// be more than a cheap SSTORE is charged in all; [EVM.chargeDeferredGas] caps
// it at the price.
func sstoreClockGas(coldAccessGas uint64) uint64 {
	if coldAccessGas != 0 {
		return sstoreClockSLoads * coldAccessGas
	}
	return sstoreClockSLoads * params.WarmStorageReadCostEIP2929
}

// Calibration of LOG clock gas, from per-opcode latencies measured while
// replaying mainnet blocks and converted to gas at the median ns/gas across
// opcodes (that of SWAP2, about 8.17 ns/gas). A count-weighted least-squares fit
// of the mean latency of LOG0-LOG4 gave about 464ns + 23ns per topic + 0.28ns
// per data byte: building the log is mostly fixed allocation and journalling
// cost, topics are only copied off the stack, and data is a memory copy.
const (
	logClockBaseGas     = 57 // per LOG
	logClockTopicGas    = 3  // per topic
	logClockDataWordGas = 1  // per 32-byte word of data, rounded up
)

// logClockGas returns the clock gas of a LOG with n topics and size bytes of
// data that expands memory for memoryExpansionGas: the memory expansion, which
// is work done during execution, plus the calibrated cost of building the log.
// It never exceeds what the LOG is charged.
func logClockGas(memoryExpansionGas, n, size uint64) uint64 {
	// Cannot overflow: the LOG's own price, which is larger, did not.
	return memoryExpansionGas + logClockBaseGas + n*logClockTopicGas + toWordSize(size)*logClockDataWordGas
}

// Calibration of code deposit clock gas. Depositing code during execution only
// hands it to the state, which hashes it; writing it to the database, which
// most of the price of params.CreateDataGas a byte pays for, happens after the
// block has executed. Measured while replaying mainnet blocks, a deposit takes
// about 0.04ns per gas of its price, under 0.5% of it at the median ns/gas
// across opcodes; the clock gas is 0.6% of the price, 1.2 gas a byte.
const codeDepositClockGasPerFiveBytes = 6

// codeDepositClockGas returns the clock gas of depositing size bytes of code,
// rounded up. It never exceeds what the deposit is charged.
func codeDepositClockGas(size uint64) uint64 {
	// Cannot overflow: no gas limit pays for code anywhere near that large.
	return (size*codeDepositClockGasPerFiveBytes + 4) / 5
}
