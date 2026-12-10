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
	"bytes"
	"math"
	"sort"

	"github.com/ava-labs/libevm/common"
)

// The tests check the samples that the profiler takes, row by row, through
// the pooled statistics below, which they compute from every sample that the
// profiler tallies while [opLatencyTestSetup] has installed opLatencyTestSink,
// whether or not in a transaction.

type opLatencyKey struct {
	op  OpCode
	gas uint64
}

type opLatencyTxKey struct {
	intrinsicGas uint64
	ranCode      bool
}

// OpLatencyStat pools the samples of an instruction row.
type OpLatencyStat struct {
	Op    OpCode
	Gas   uint64
	Count uint64
	// Mean and StdDev are of the samples as tallied, Reads the mean clock
	// reads.
	Mean, StdDev, Reads float64
}

// OpLatencyTxStat pools the samples of a transaction row.
type OpLatencyTxStat struct {
	IntrinsicGas        uint64
	RanCode             bool
	Count               uint64
	Mean, StdDev, Reads float64
}

// OpLatencyPrecompileStat pools the samples of a precompile row.
type OpLatencyPrecompileStat struct {
	Address             common.Address
	Gas                 uint64
	OutOfGas            bool
	Count               uint64
	Mean, StdDev, Reads float64
}

// OpLatencyCodeDepositStat pools the samples of a code deposit row.
type OpLatencyCodeDepositStat struct {
	Gas, Count          uint64
	Mean, StdDev, Reads float64
}

// OpLatencyTaskStat pools the samples of a task row.
type OpLatencyTaskStat struct {
	Kind                OpLatencyTaskKind
	Gas, Count          uint64
	Mean, StdDev, Reads float64
}

// installOpLatencyTestSink starts pooling every sample afresh.
func installOpLatencyTestSink() {
	opLatencyTestSink = &opLatencySink{rows: &OpLatencyTxRows{index: make(map[OpLatencyRow]int32)}}
}

// ResetOpLatencyStats discards every sample pooled so far, and every tally
// collected.
func ResetOpLatencyStats() {
	if opLatencyTestSink != nil {
		installOpLatencyTestSink()
	}
	ResetOpLatencyTxRows()
}

// opLatencyPooled returns every row pooled so far of the given kind, with its
// count, mean, standard deviation and mean reads.
func opLatencyPooled(kind OpLatencyRowKind) []opLatencyPooledRow {
	s := opLatencyTestSink
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []opLatencyPooledRow
	for _, smp := range s.rows.Samples {
		if smp.Row.Kind != kind {
			continue
		}
		n := float64(smp.Count)
		mean := float64(smp.Nanos) / n
		var variance float64
		if smp.Count > 1 {
			variance = max(0, (smp.SumSq-mean*float64(smp.Nanos))/(n-1))
		}
		out = append(out, opLatencyPooledRow{smp.Row, smp.Count, mean, math.Sqrt(variance), float64(smp.Reads) / n})
	}
	return out
}

type opLatencyPooledRow struct {
	row                 OpLatencyRow
	count               uint64
	mean, stdDev, reads float64
}

func opLatencyInstructionStats(kind OpLatencyRowKind) []OpLatencyStat {
	var out []OpLatencyStat
	for _, p := range opLatencyPooled(kind) {
		out = append(out, OpLatencyStat{p.row.Op, p.row.Gas, p.count, p.mean, p.stdDev, p.reads})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Op != out[j].Op {
			return out[i].Op < out[j].Op
		}
		return out[i].Gas < out[j].Gas
	})
	return out
}

// OpLatencyStats returns the instruction rows, ordered by opcode and gas.
func OpLatencyStats() []OpLatencyStat { return opLatencyInstructionStats(OpLatencyInstructionRow) }

// OpLatencyCallOutOfGasStats returns the rows of calls out of gas.
func OpLatencyCallOutOfGasStats() []OpLatencyStat {
	return opLatencyInstructionStats(OpLatencyCallOutOfGasRow)
}

// OpLatencyCreateCollisionStats returns the rows of creation collisions.
func OpLatencyCreateCollisionStats() []OpLatencyStat {
	return opLatencyInstructionStats(OpLatencyCreateCollisionRow)
}

// OpLatencyTxStats returns the transaction rows, those that ran no code
// first, then by gas.
func OpLatencyTxStats() []OpLatencyTxStat {
	var out []OpLatencyTxStat
	for _, p := range opLatencyPooled(OpLatencyTxRow) {
		out = append(out, OpLatencyTxStat{p.row.Gas, p.row.Flag, p.count, p.mean, p.stdDev, p.reads})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].RanCode != out[j].RanCode {
			return !out[i].RanCode
		}
		return out[i].IntrinsicGas < out[j].IntrinsicGas
	})
	return out
}

// OpLatencyPrecompileStats returns the precompile rows, by address, those
// out of gas last, then by gas.
func OpLatencyPrecompileStats() []OpLatencyPrecompileStat {
	var out []OpLatencyPrecompileStat
	for _, p := range opLatencyPooled(OpLatencyPrecompileRow) {
		out = append(out, OpLatencyPrecompileStat{p.row.Addr, p.row.Gas, p.row.Flag, p.count, p.mean, p.stdDev, p.reads})
	}
	sort.Slice(out, func(i, j int) bool {
		if c := bytes.Compare(out[i].Address[:], out[j].Address[:]); c != 0 {
			return c < 0
		}
		if out[i].OutOfGas != out[j].OutOfGas {
			return !out[i].OutOfGas
		}
		return out[i].Gas < out[j].Gas
	})
	return out
}

// OpLatencyCodeDepositStats returns the code deposit rows, by gas.
func OpLatencyCodeDepositStats() []OpLatencyCodeDepositStat {
	var out []OpLatencyCodeDepositStat
	for _, p := range opLatencyPooled(OpLatencyCodeDepositRow) {
		out = append(out, OpLatencyCodeDepositStat{p.row.Gas, p.count, p.mean, p.stdDev, p.reads})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Gas < out[j].Gas })
	return out
}

// OpLatencyTaskStats returns the task rows, by kind and gas.
func OpLatencyTaskStats() []OpLatencyTaskStat {
	var out []OpLatencyTaskStat
	for _, p := range opLatencyPooled(OpLatencyTaskRow) {
		out = append(out, OpLatencyTaskStat{p.row.Task, p.row.Gas, p.count, p.mean, p.stdDev, p.reads})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Gas < out[j].Gas
	})
	return out
}
