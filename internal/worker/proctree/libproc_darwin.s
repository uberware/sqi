// SPDX-License-Identifier: AGPL-3.0-or-later

// Trampolines for the libSystem functions libproc_darwin.go imports, in the
// form golang.org/x/sys/unix generates for its own.

#include "textflag.h"

TEXT libc_proc_pid_rusage_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_proc_pid_rusage(SB)
GLOBL	·procPidRusageTrampolineAddr(SB), RODATA, $8
DATA	·procPidRusageTrampolineAddr(SB)/8, $libc_proc_pid_rusage_trampoline<>(SB)

