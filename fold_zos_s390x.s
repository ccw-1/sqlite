//go:build zos && s390x

// Copyright (c) 2026 CW Cheung. MIT licence, see LICENSE.

#include "textflag.h"

// func translateBlocks(b []byte, table *[256]byte) int
//
// Maps every byte of b through table with TR and returns how many bytes it
// translated, which is all of them. The caller's table decides the mapping, so one
// instruction serves folding, upper casing and any other byte permutation. Whole 256-byte blocks use TR with L=FF. The remaining 1 to 255
// bytes are one EXECUTE of the same instruction with its length byte ORed in from
// a register, the idiom IBM's own IGZQCLS scan helper uses: BRAS saves the address
// of the instruction after itself, which is the template, and branches over the
// template to the EXECUTE.
//
// EXECUTE ORs the rightmost byte of its R1 register into the second byte of the
// target instruction, and an R1 field of zero means "no ORing", so a nonzero
// register carries the length. TR is opcode DC and TRTR is D0: a D0 template only
// tests and never translates, which shows up as a silent no-op.
TEXT ·translateBlocks(SB), NOSPLIT, $0-40
	MOVD	b_base+0(FP), R1
	MOVD	b_len+8(FP), R6
	MOVD	table+24(FP), R4
	MOVD	$0, R7                          // bytes folded
loop:
	CMP	R6, $256
	BLT	tail
	WORD	$0xDCFF1000                     // TR 0(256,R1),0(R4)
	BYTE	$0x40
	BYTE	$0x00
	ADD	$256, R1
	ADD	$-256, R6
	ADD	$256, R7
	BR	loop
tail:
	CMP	R6, $0
	BEQ	done
	MOVD	R6, R3
	ADD	$-1, R3                         // the length field is length minus one
	WORD	$0xA7250005                     // BRAS 2,*+10: R2 = template, branch to EX
	WORD	$0xDC001000                     // TR 0(0,R1),0(R4), length from R3
	BYTE	$0x40
	BYTE	$0x00
	WORD	$0x44302000                     // EX 3,0(0,R2)
	ADD	R6, R7
done:
	MOVD	R7, ret+32(FP)
	RET
