// Copyright (C) 2026  mieru authors
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

//go:build amd64 && !purego

#include "textflag.h"

// W[8..15] of the HMAC-SHA256 outer block (64 + 32 = 96 bytes = 768 bits).
DATA sha256OuterPad<>+0(SB)/4, $0x80000000
DATA sha256OuterPad<>+4(SB)/4, $0x00000000
DATA sha256OuterPad<>+8(SB)/4, $0x00000000
DATA sha256OuterPad<>+12(SB)/4, $0x00000000
DATA sha256OuterPad<>+16(SB)/4, $0x00000000
DATA sha256OuterPad<>+20(SB)/4, $0x00000000
DATA sha256OuterPad<>+24(SB)/4, $0x00000000
DATA sha256OuterPad<>+28(SB)/4, $0x00000300
GLOBL sha256OuterPad<>(SB), RODATA, $32

#define INNER4(off) \
	MOVOU       off(SI), X0 \
	SHA256RNDS2 X0, X1, X2 \
	PSHUFD      $0x0e, X0, X0 \
	SHA256RNDS2 X0, X2, X1

#define OUTER_MID(m, off, prev, target) \
	MOVO        m, X0 \
	MOVOU       off(AX), X8 \
	PADDD       X8, X0 \
	SHA256RNDS2 X0, X1, X2 \
	MOVO        m, X7 \
	PALIGNR     $0x04, prev, X7 \
	PADDD       X7, target \
	SHA256MSG2  m, target \
	PSHUFD      $0x0e, X0, X0 \
	SHA256RNDS2 X0, X2, X1 \
	SHA256MSG1  m, prev

#define OUTER_TAIL(m, off, prev, target) \
	MOVO        m, X0 \
	MOVOU       off(AX), X8 \
	PADDD       X8, X0 \
	SHA256RNDS2 X0, X1, X2 \
	MOVO        m, X7 \
	PALIGNR     $0x04, prev, X7 \
	PADDD       X7, target \
	SHA256MSG2  m, target \
	PSHUFD      $0x0e, X0, X0 \
	SHA256RNDS2 X0, X2, X1

// func cpuidAMD64(eaxArg, ecxArg uint32) (eax, ebx, ecx, edx uint32)
TEXT ·cpuidAMD64(SB), NOSPLIT, $0-24
	MOVL eaxArg+0(FP), AX
	MOVL ecxArg+4(FP), CX
	CPUID
	MOVL AX, eax+8(FP)
	MOVL BX, ebx+12(FP)
	MOVL CX, ecx+16(FP)
	MOVL DX, edx+20(FP)
	RET

// func hmacHintSHANIAMD64(m *HintMidstate, kwIn *[64]uint32, out *[8]uint32)
TEXT ·hmacHintSHANIAMD64(SB), NOSPLIT, $0-24
	MOVQ    m+0(FP), DI
	MOVQ    kwIn+8(FP), SI
	MOVQ    out+16(FP), DX

	// Load m.ipad[0..7] and reorder [A,B,C,D],[E,F,G,H] -> X1=[F,E,B,A] (ABEF), X2=[H,G,D,C] (CDGH).
	MOVOU   0(DI), X1
	MOVOU   16(DI), X2
	PSHUFD  $0xb1, X1, X1
	PSHUFD  $0x1b, X2, X2
	MOVO    X1, X7
	PALIGNR $0x08, X2, X1
	PBLENDW $0xf0, X7, X2
	MOVO    X1, X9
	MOVO    X2, X10

	// Inner SHA-256 block: 64 rounds using precomputed kwIn[0..63].
	INNER4(0)
	INNER4(16)
	INNER4(32)
	INNER4(48)
	INNER4(64)
	INNER4(80)
	INNER4(96)
	INNER4(112)
	INNER4(128)
	INNER4(144)
	INNER4(160)
	INNER4(176)
	INNER4(192)
	INNER4(208)
	INNER4(224)
	INNER4(240)

	// Finalize inner digest into X3 = W[0..3] and X4 = W[4..7] for the outer block.
	PADDD   X9, X1
	PADDD   X10, X2
	PSHUFD  $0x1b, X1, X3
	PSHUFD  $0xb1, X2, X4
	MOVO    X3, X7
	PBLENDW $0xf0, X4, X3
	PALIGNR $0x08, X7, X4

	// Load m.opad[0..7] and reorder to ABEF (X1), CDGH (X2).
	MOVOU   32(DI), X1
	MOVOU   48(DI), X2
	PSHUFD  $0xb1, X1, X1
	PSHUFD  $0x1b, X2, X2
	MOVO    X1, X7
	PALIGNR $0x08, X2, X1
	PBLENDW $0xf0, X7, X2
	MOVO    X1, X9
	MOVO    X2, X10

	// Load outer block padding W[8..15] into X5, X6 and K constants pointer into AX.
	LEAQ    sha256OuterPad<>+0(SB), AX
	MOVOU   0(AX), X5
	MOVOU   16(AX), X6
	LEAQ    ·sha256K+0(SB), AX

	// Outer rounds 0..3 (m0 = X3).
	MOVO        X3, X0
	MOVOU       0(AX), X8
	PADDD       X8, X0
	SHA256RNDS2 X0, X1, X2
	PSHUFD      $0x0e, X0, X0
	SHA256RNDS2 X0, X2, X1

	// Outer rounds 4..7 (m1 = X4).
	MOVO        X4, X0
	MOVOU       16(AX), X8
	PADDD       X8, X0
	SHA256RNDS2 X0, X1, X2
	PSHUFD      $0x0e, X0, X0
	SHA256RNDS2 X0, X2, X1
	SHA256MSG1  X4, X3

	// Outer rounds 8..11 (m2 = X5).
	MOVO        X5, X0
	MOVOU       32(AX), X8
	PADDD       X8, X0
	SHA256RNDS2 X0, X1, X2
	PSHUFD      $0x0e, X0, X0
	SHA256RNDS2 X0, X2, X1
	SHA256MSG1  X5, X4

	// Outer rounds 12..51.
	OUTER_MID(X6, 48, X5, X3)
	OUTER_MID(X3, 64, X6, X4)
	OUTER_MID(X4, 80, X3, X5)
	OUTER_MID(X5, 96, X4, X6)
	OUTER_MID(X6, 112, X5, X3)
	OUTER_MID(X3, 128, X6, X4)
	OUTER_MID(X4, 144, X3, X5)
	OUTER_MID(X5, 160, X4, X6)
	OUTER_MID(X6, 176, X5, X3)
	OUTER_MID(X3, 192, X6, X4)

	// Outer rounds 52..59.
	OUTER_TAIL(X4, 208, X3, X5)
	OUTER_TAIL(X5, 224, X4, X6)

	// Outer rounds 60..63 (m3 = X6).
	MOVO        X6, X0
	MOVOU       240(AX), X8
	PADDD       X8, X0
	SHA256RNDS2 X0, X1, X2
	PSHUFD      $0x0e, X0, X0
	SHA256RNDS2 X0, X2, X1

	// Finalize outer digest and store [d0..d7] to out.
	PADDD   X9, X1
	PADDD   X10, X2
	PSHUFD  $0x1b, X1, X1
	PSHUFD  $0xb1, X2, X2
	MOVO    X1, X7
	PBLENDW $0xf0, X2, X1
	PALIGNR $0x08, X7, X2
	MOVOU   X1, 0(DX)
	MOVOU   X2, 16(DX)
	RET
