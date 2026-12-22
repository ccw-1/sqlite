//go:build zos && s390x

// Copyright (c) 2026 CW Cheung. MIT licence, see LICENSE.

#include "textflag.h"

// The two trim helpers scan with a 256-byte table that marks the bytes to keep:
// TRTR for the trailing end, TRT for the leading end. Both are SS format, so their
// L field bounds one 256-byte block and there is no condition-code 3 recovery; the
// last 1 to 255 bytes are one EXECUTE of the same template with the length ORed in
// from a register (BRAS saves the template address and branches over it, the idiom
// IBM's IGZQCLS uses).
//
// Each returns the answer as a length when it finds a kept byte, and as minus the
// length plus one when every byte is trimmable.

// func trimLeftTableBlocks(s string, table *[256]byte) int
//
// TRT walks left to right and stops at the first byte whose table entry is
// non-zero, which is the first byte to keep; it leaves that address in R1.
TEXT ·trimLeftTableBlocks(SB), NOSPLIT, $0-40
	MOVD	s_base+0(FP), R5                // start of the field
	MOVD	s_len+8(FP), R6                 // length, kept for the all-trimmed answer
	MOVD	table+16(FP), R4
	MOVD	R5, R1                          // scan pointer
	MOVD	R6, R7                          // bytes not yet scanned
loop:
	CMP	R7, $0
	BEQ	none
	CMP	R7, $256
	BLT	tail
	WORD	$0xDDFF1000                     // TRT 0(256,R1),0(R4)
	BYTE	$0x40
	BYTE	$0x00
	BNE	found
	ADD	$256, R1
	ADD	$-256, R7
	BR	loop
tail:
	MOVD	R7, R3
	SUB	$1, R3                          // the length field is length minus one
	WORD	$0xA7250005                     // BRAS 2,*+10: R2 = template, branch to EX
	WORD	$0xDD001000                     // TRT 0(0,R1),0(R4), length from R3
	BYTE	$0x40
	BYTE	$0x00
	WORD	$0x44302000                     // EX 3,0(0,R2)
	BEQ	none
found:
	SUB	R5, R1                          // index of the first byte to keep
	MOVD	R1, ret+24(FP)
	RET
none:
	MOVD	R6, R1
	ADD	$1, R1
	MOVD	$0, R0
	SUB	R1, R0
	MOVD	R0, ret+24(FP)                  // -(length + 1)
	RET

// func trimRightTableBlocks(s string, table *[256]byte) int
//
// TRTR walks right to left and stops at the first byte whose table entry is
// non-zero, which is the last byte to keep; it leaves that address in R1.
TEXT ·trimRightTableBlocks(SB), NOSPLIT, $0-40
	MOVD	s_base+0(FP), R5
	MOVD	s_len+8(FP), R6
	MOVD	table+16(FP), R4
	MOVD	R6, R7
loop:
	CMP	R7, $0
	BEQ	none
	CMP	R7, $256
	BLT	tail
	MOVD	R5, R1
	ADD	R7, R1
	SUB	$1, R1                          // rightmost byte of this block
	WORD	$0xD0FF1000                     // TRTR 0(256,R1),0(R4)
	BYTE	$0x40
	BYTE	$0x00
	BNE	found
	SUB	$256, R7
	BR	loop
tail:
	MOVD	R5, R1
	ADD	R7, R1
	SUB	$1, R1                          // rightmost byte left
	MOVD	R7, R3
	SUB	$1, R3
	WORD	$0xA7250005                     // BRAS 2,*+10: R2 = template, branch to EX
	WORD	$0xD0001000                     // TRTR 0(0,R1),0(R4), length from R3
	BYTE	$0x40
	BYTE	$0x00
	WORD	$0x44302000                     // EX 3,0(0,R2)
	BEQ	none
found:
	SUB	R5, R1                          // offset of the last byte to keep
	ADD	$1, R1
	MOVD	R1, ret+24(FP)
	RET
none:
	MOVD	R6, R1
	ADD	$1, R1
	MOVD	$0, R0
	SUB	R1, R0
	MOVD	R0, ret+24(FP)
	RET
