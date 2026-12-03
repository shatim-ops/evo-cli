// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

#include "textflag.h"

TEXT libcFgetattrlistTrampoline<>(SB),NOSPLIT,$0-0
	JMP libc_fgetattrlist(SB)
GLOBL ·libcFgetattrlistAddr(SB), RODATA, $8
DATA ·libcFgetattrlistAddr(SB)/8, $libcFgetattrlistTrampoline<>(SB)
