//go:build goexperiment.simd && amd64 && !go1.28

// The (experimental) SIMD support changed behavior
// from Go 1.27 to Go 1.28: In Go 1.27, Uint8x32.ExtendToUint16
// doubles the vector width, i.e. results in a Uint16x32.
//
// In Go 1.28, Uint8x32.ExtendToUint16 no longer doubles,
// i.e. returns a Uint16x16, effectively losing elements.
//
// This file contains the pre-go1.28 code,
// scan_go128_amd64.go contains the go1.28+ code.

package pforenc

import "simd/archsimd"

// Widen the two groups of byte counts to uint16 lanes (so that
// 128+128 = 256 fits), fold them into cnt[b] for b=0..31,
// then widen again to the uint32 lanes of output.cnt.
func foldCounts(acc archsimd.Uint8x64, cnt *[32 + 24]uint32) {
	sum := acc.GetLo().ExtendToUint16().Add(acc.GetHi().ExtendToUint16())
	sum.GetLo().ExtendToUint32().Store(cnt[0:16])
	sum.GetHi().ExtendToUint32().Store(cnt[16:32])
}
