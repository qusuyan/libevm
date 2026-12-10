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

// sstoreClockGas returns the clock gas of an SSTORE that is charged
// coldAccessGas for accessing a cold slot (zero if the slot is warm): what an
// SLOAD of the same slot would cost.
func sstoreClockGas(coldAccessGas uint64) uint64 {
	if coldAccessGas != 0 {
		return coldAccessGas
	}
	return params.WarmStorageReadCostEIP2929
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
