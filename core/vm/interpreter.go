// Copyright 2014 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package vm

import (
	"github.com/ava-labs/libevm/common"
	"github.com/ava-labs/libevm/common/math"
	"github.com/ava-labs/libevm/crypto"
	"github.com/ava-labs/libevm/log"
)

// Config are the configuration options for the Interpreter
type Config struct {
	Tracer                   EVMLogger // Opcode logger
	NoBaseFee                bool      // Forces the EIP-1559 baseFee to 0 (needed for 0 price calls)
	EnablePreimageRecording  bool      // Enables recording of SHA3/keccak preimages
	ParallelExecutionType    any       // Stores a parallel executor factory for callers that opt in
	ParallelTxnStateType     any       // Stores a speculative txn-state factory for callers that opt in
	ParallelExecutionWorkers int       // Worker count hint for parallel tx execution (0 means runtime default)
	ExtraEips                []int     // Additional EIPS that are to be enabled
}

// ScopeContext contains the things that are per-call, such as stack and memory,
// but not transients like pc and gas
type ScopeContext struct {
	Memory   *Memory
	Stack    *Stack
	Contract *Contract
}

// EVMInterpreter represents an EVM interpreter
type EVMInterpreter struct {
	evm   *EVM
	table *JumpTable

	hasher    crypto.KeccakState // Keccak256 hasher instance shared across opcodes
	hasherBuf common.Hash        // Keccak256 hasher result array shared across opcodes

	readOnly   bool   // Whether to throw on stateful modifications
	returnData []byte // Last CALL's return data for subsequent reuse

	// Per-instruction latency profiling; see op_latency.go.
	opLatencyFrame bool // Whether a profiled top-level call is running
	// The time to cut out of the innermost sample under way in a profiled
	// frame, that of the current instruction or of a precompile run or code
	// deposit made under it: the time of the call frames, precompile runs and
	// code deposits nested in it. Outside profiled frames, opLatencyRootNanos
	// serves instead.
	opLatencyChildNanos int64
	opLatencyChildReads uint64 // Clock reads that cutting out opLatencyChildNanos leaves in the sample; see [OpLatencyTxRowSample]
	opLatencyRootNanos  int64  // Total time spent at the top level in profiled call frames, precompile runs and code deposits; see [EVM.BeginOpLatencyTx]
	opLatencyRootReads  uint64 // Clock reads that the time outside the interpreter loop includes besides its own, accumulated like opLatencyRootNanos
	opLatencyRootFrames uint64 // Number of profiled top-level call frames run
	opLatencyNestedGas  uint64 // Gas consumed by calls back into the EVM since the innermost profiled precompile run or code deposit began
	// Total time spent applying profiled transactions, and their number, each
	// of which leaves one more clock read in the sample of a task under way;
	// see [OpLatencyTask].
	opLatencyAppliedNanos int64
	opLatencyAppliedTxs   uint64
	// The tally of the rows of the transaction being profiled, if any, and of
	// the last one ended that has not been taken; see [OpLatencyTxRows].
	opLatencyTxRows     *OpLatencyTxRows
	opLatencyDoneTxRows *OpLatencyTxRows
	// Whether the creation that the current instruction made found its address
	// taken, and the gas it burned; see [EVMInterpreter.opLatencyCollided].
	opLatencyCollision    bool
	opLatencyCollisionGas uint64
}

// NewEVMInterpreter returns a new instance of the Interpreter.
func NewEVMInterpreter(evm *EVM) *EVMInterpreter {
	// If jump table was not initialised we set the default one.
	var table *JumpTable
	switch {
	case evm.chainRules.IsCancun:
		table = &cancunInstructionSet
	case evm.chainRules.IsShanghai:
		table = &shanghaiInstructionSet
	case evm.chainRules.IsMerge:
		table = &mergeInstructionSet
	case evm.chainRules.IsLondon:
		table = &londonInstructionSet
	case evm.chainRules.IsBerlin:
		table = &berlinInstructionSet
	case evm.chainRules.IsIstanbul:
		table = &istanbulInstructionSet
	case evm.chainRules.IsConstantinople:
		table = &constantinopleInstructionSet
	case evm.chainRules.IsByzantium:
		table = &byzantiumInstructionSet
	case evm.chainRules.IsEIP158:
		table = &spuriousDragonInstructionSet
	case evm.chainRules.IsEIP150:
		table = &tangerineWhistleInstructionSet
	case evm.chainRules.IsHomestead:
		table = &homesteadInstructionSet
	default:
		table = &frontierInstructionSet
	}
	var extraEips []int
	if len(evm.Config.ExtraEips) > 0 {
		// Deep-copy jumptable to prevent modification of opcodes in other tables
		table = copyJumpTable(table)
	}
	for _, eip := range evm.Config.ExtraEips {
		if err := EnableEIP(eip, table); err != nil {
			// Disable it, so caller can check if it's activated or not
			log.Error("EIP activation failed", "eip", eip, "error", err)
		} else {
			extraEips = append(extraEips, eip)
		}
	}
	evm.Config.ExtraEips = extraEips
	return &EVMInterpreter{evm: evm, table: table}
}

// Run loops and evaluates the contract's code with the given input data and returns
// the return byte-slice and an error if one occurred.
//
// It's important to note that any errors returned by the interpreter should be
// considered a revert-and-consume-all-gas operation except for
// ErrExecutionReverted which means revert-and-keep-gas-left.
func (in *EVMInterpreter) Run(contract *Contract, input []byte, readOnly bool) (ret []byte, err error) {
	// Increment the call depth which is restricted to 1024
	in.evm.depth++
	defer func() { in.evm.depth-- }()

	// Make sure the readOnly is only set if we aren't in readOnly yet.
	// This also makes sure that the readOnly flag isn't removed for child calls.
	if readOnly && !in.readOnly {
		in.readOnly = true
		defer func() { in.readOnly = false }()
	}

	// Reset the previous call's return data. It's unimportant to preserve the old buffer
	// as every returning call will return new data anyway.
	in.returnData = nil

	// Don't bother with the execution if there's no code.
	if len(contract.Code) == 0 {
		return nil, nil
	}

	var (
		op          OpCode        // current opcode
		mem         = NewMemory() // bound memory
		stack       = newstack()  // local stack
		callContext = &ScopeContext{
			Memory:   mem,
			Stack:    stack,
			Contract: contract,
		}
		// For optimisation reason we're using uint64 as the program counter.
		// It's theoretically possible to go above 2^64. The YP defines the PC
		// to be uint256. Practically much less so feasible.
		pc   = uint64(0) // program counter
		cost uint64
		// copies used by tracer
		pcCopy  uint64 // needed for the deferred EVMLogger
		gasCopy uint64 // for EVMLogger to log gas remaining before execution
		logged  bool   // deferred EVMLogger should ignore already logged steps
		res     []byte // result of the opcode execution function
		debug   = in.evm.Config.Tracer != nil
	)
	// Don't move this deferred function, it's placed before the capturestate-deferred method,
	// so that it gets executed _after_: the capturestate needs the stacks before
	// they are returned to the pools
	defer func() {
		returnStack(stack)
	}()
	contract.Input = input

	if debug {
		defer func() {
			if err != nil {
				if !logged {
					in.evm.Config.Tracer.CaptureState(pcCopy, op, gasCopy, cost, callContext, in.returnData, in.evm.depth, err)
				} else {
					in.evm.Config.Tracer.CaptureFault(pcCopy, op, gasCopy, cost, callContext, in.evm.depth, err)
				}
			}
		}()
	}
	// Per-instruction latency profiling. The outermost frame turns it on for
	// the call frames nested under it.
	var (
		prof       = in.opLatencyFrame // whether this call is being profiled
		opStart    int64               // start time of the current instruction
		opGas      uint64              // gas charged for the current instruction
		opGasLeft  uint64              // gas the frame had left when the current instruction began
		opDeferred uint64              // gas the current instruction deferred; see [EVM.SplitGasCost]
	)
	if !prof && opLatency.enabled.Load() {
		// Time the outermost frame so that a transaction can tell the time it
		// spends outside the interpreter loop from the time inside it, which
		// is already recorded per instruction; see [EVM.BeginOpLatencyTx].
		rootStart := opLatencyNow()
		prof = true
		in.opLatencyFrame = true
		defer func() {
			in.opLatencyFrame = false
			in.opLatencyRootReads++
			in.opLatencyRootFrames++
			in.opLatencyRootNanos += opLatencyNow() - rootStart
		}()
	}
	if prof {
		outerChildNanos, outerChildReads, frameStart := in.opLatencyChildNanos, in.opLatencyChildReads, opLatencyNow()
		defer func() {
			// A call or creation that cannot pay for itself starts no frame and
			// burns all the gas this one had left. It is recorded on its own,
			// timed up to here: telling it from other errors is not part of it.
			if err != nil {
				end := opLatencyNow()
				if opLatencyCallOutOfGas(op, err) {
					in.opLatencyTxRows.add(OpLatencyRow{Kind: OpLatencyCallOutOfGasRow, Op: op, Gas: opGasLeft}, end-opStart, 1)
				}
			}
			// Tell the calling instruction how long this frame ran for, so that
			// it can report its latency exclusive of nested frames. Cutting the
			// frame out leaves one more clock read in its sample. The time goes
			// last, so that nothing but adding it up follows the clock read.
			in.opLatencyChildReads = outerChildReads + 1
			in.opLatencyChildNanos = outerChildNanos + opLatencyNow() - frameStart
		}()
	}
	// The Interpreter main run loop (contextual). This loop runs until either an
	// explicit STOP, RETURN or SELFDESTRUCT is executed, an error occurred during
	// the execution of one of the operations or until the done flag is set by the
	// parent context.
	for {
		if prof {
			// Bookkeeping that needs no timing goes before the clock read. No
			// frame runs before the instruction executes.
			in.opLatencyChildNanos, in.opLatencyChildReads = 0, 0
			opGasLeft, opDeferred = contract.Gas, 0
			opStart = opLatencyNow()
		}
		in.evm.forwardedCallGas = 0
		if debug {
			// Capture pre-execution values for tracing.
			logged, pcCopy, gasCopy = false, pc, contract.Gas
		}
		// Get the operation from the jump table and validate the stack to ensure there are
		// enough stack items available to perform the operation.
		op = contract.GetOp(pc)
		operation := in.table[op]
		cost = operation.constantGas // For tracing
		// Validate stack
		if sLen := stack.len(); sLen < operation.minStack {
			return nil, &ErrStackUnderflow{stackLen: sLen, required: operation.minStack}
		} else if sLen > operation.maxStack {
			return nil, &ErrStackOverflow{stackLen: sLen, limit: operation.maxStack}
		}
		if !contract.UseGas(cost) {
			return nil, ErrOutOfGas
		}
		if operation.dynamicGas != nil {
			// All ops with a dynamic memory usage also has a dynamic gas cost.
			var memorySize uint64
			// calculate the new memory size and expand the memory to fit
			// the operation
			// Memory check needs to be done prior to evaluating the dynamic gas portion,
			// to detect calculation overflows
			if operation.memorySize != nil {
				memSize, overflow := operation.memorySize(stack)
				if overflow {
					return nil, ErrGasUintOverflow
				}
				// memory is expanded in words of 32 bytes. Gas
				// is also calculated in words.
				if memorySize, overflow = math.SafeMul(toWordSize(memSize), 32); overflow {
					return nil, ErrGasUintOverflow
				}
			}
			// Consume the gas and return an error if not enough gas is available.
			// cost is explicitly set so that the capture state defer method can get the proper cost
			var dynamicCost uint64
			in.evm.hasClockGas = false
			dynamicCost, err = operation.dynamicGas(in.evm, contract, stack, mem, memorySize)
			cost += dynamicCost // for tracing
			if forwarded := in.evm.forwardedCallGas; forwarded > 0 {
				if err != nil || forwarded > dynamicCost || !contract.TransferGas(dynamicCost) {
					return nil, ErrOutOfGas
				}
				in.evm.ConsumeTopLevelGas(dynamicCost - forwarded)
			} else if in.evm.splitGasCost && in.evm.hasClockGas {
				// The contract pays for the opcode in full, but the scheduler
				// clock advances only by the clock gas its gas function
				// reported; the rest is deferred. See [EVM.SplitGasCost].
				if err != nil || !contract.TransferGas(dynamicCost) {
					return nil, ErrOutOfGas
				}
				in.evm.chargeDeferredGas(dynamicCost, in.evm.clockGas)
				opDeferred = dynamicCost - min(dynamicCost, in.evm.clockGas)
			} else if AlignSchedulerGasWithExecutionTime && operation.executionWriteOp {
				if err != nil || !contract.TransferGas(dynamicCost) {
					return nil, ErrOutOfGas
				}
				in.evm.ConsumeTopLevelGas(operation.schedulerAccountingGas)
			} else if err != nil || !contract.UseGas(dynamicCost) {
				return nil, ErrOutOfGas
			}
			// Do tracing before memory expansion
			if debug {
				in.evm.Config.Tracer.CaptureState(pc, op, gasCopy, cost, callContext, in.returnData, in.evm.depth, err)
				logged = true
			}
			if memorySize > 0 {
				mem.Resize(memorySize)
			}
		} else if debug {
			in.evm.Config.Tracer.CaptureState(pc, op, gasCopy, cost, callContext, in.returnData, in.evm.depth, err)
			logged = true
		}
		if prof {
			// Gas forwarded to a callee is not consumed by this instruction,
			// and nor is the stipend that a call transferring value adds to it.
			// It has to be read now as nested frames overwrite it. Under
			// deferred gas accounting, an instruction is recorded against
			// the gas it advances the scheduler clock by, without the gas it
			// defers, which pays for work done after execution.
			opGas = cost - in.evm.forwardedCallGas - opLatencyStipend(op, stack, in.readOnly) - opDeferred
		}
		// execute the operation
		res, err = operation.execute(&pc, in, callContext)
		if prof {
			end := opLatencyNow()
			nanos, reads := end-opStart-in.opLatencyChildNanos, 1+in.opLatencyChildReads
			if in.opLatencyCollision {
				// A creation that found its address taken burned the gas it
				// was to give the new contract. It is recorded on its own.
				in.opLatencyCollision = false
				in.opLatencyTxRows.add(OpLatencyRow{Kind: OpLatencyCreateCollisionRow, Op: op, Gas: opGas + in.opLatencyCollisionGas}, nanos, reads)
			} else {
				in.opLatencyTxRows.addInstruction(op, opGas, nanos, reads)
			}
		}
		if err != nil {
			break
		}
		pc++
	}

	if err == errStopToken {
		err = nil // clear stop token error
	}

	return res, err
}
