package runtime

import "testing"

// The scheduler plans RAM budgets from these samples. VmRSS must not leak
// in: an mmap'd 20GB weight file makes RSS balloon while the real pressure
// (anonymous pages) stays around 1GB.
func TestMemKBFromStatusUsesAnonPlusShmem(t *testing.T) {
	t.Parallel()

	status := `Name:	llama-server
Umask:	0022
State:	S (sleeping)
VmPeak:	30000000 kB
VmSize:	25000000 kB
VmRSS:	18912348 kB
RssAnon:	  852360 kB
RssFile:	17925728 kB
RssShmem:	  134260 kB
VmData:	2000000 kB
`
	// 852360 + 134260, NOT the 18.9GB VmRSS.
	if got := memKBFromStatus(status); got != 852360+134260 {
		t.Fatalf("memKBFromStatus = %d, want RssAnon+RssShmem = %d", got, 852360+134260)
	}
}

// Kernels without the RssAnon field (pre-3.4) fall back to VmRSS instead of
// reporting zero, which would make the entry look free.
func TestMemKBFromStatusFallbackToVmRSS(t *testing.T) {
	t.Parallel()

	status := `Name:	old-kernel
VmRSS:	   12345 kB
VmData:     2000 kB
`
	if got := memKBFromStatus(status); got != 12345 {
		t.Fatalf("memKBFromStatus = %d, want VmRSS fallback 12345", got)
	}
}

func TestMemKBFromStatusEmpty(t *testing.T) {
	t.Parallel()
	if got := memKBFromStatus(""); got != 0 {
		t.Fatalf("memKBFromStatus(\"\") = %d, want 0", got)
	}
}
