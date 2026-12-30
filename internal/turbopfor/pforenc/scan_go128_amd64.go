//go:build goexperiment.simd && amd64 && go1.28

// See scan_go127_amd64.go for context/rationale.

package pforenc

import "simd/archsimd"

// Widen the two groups of byte counts to uint16 lanes (so that
// 128+128 = 256 fits), fold them into cnt[b] for b=0..31,
// then widen again to the uint32 lanes of output.cnt.
func foldCounts(acc archsimd.Uint8x64, cnt *[32 + 24]uint32) {
	sum := acc.ExtendToUint16().Add(acc.Hi().Enlarge().ExtendToUint16())
	sum.ExtendToUint32().StoreArray((*[16]uint32)(cnt[0:16]))
	sum.Hi().Enlarge().ExtendToUint32().StoreArray((*[16]uint32)(cnt[16:32]))
}
