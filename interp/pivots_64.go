//go:build !386 && !arm && !mips && !mipsle

package interp

import "unsafe"

// On a 64-bit int the pivots of a Memory{Int64} (#81) are the []int go-blas
// takes, with no copy: int and int64 have one size and one alignment, so the
// typed store is read and written through the same bytes. pivots_32.go is the
// copy of the architectures whose int is narrower.

// read is the pivots to read, a view of the live store: the routine must not
// write through it.
func (p pivots) read() []int {
	if p.mem == nil {
		return nil
	}
	s, _ := p.mem.Int64s(p.start, p.start+p.ext)
	return asInts(s)
}

// out is the pivots a routine writes, a view of the live store (the old values
// recorded first for the undo log), and the call that makes the writes final,
// which here is none: the routine has written them.
func (p pivots) out() ([]int, func()) {
	if p.mem == nil {
		return nil, func() {}
	}
	s, _ := p.mem.WrittenInt64s(p.start, p.start+p.ext)
	return asInts(s), func() {}
}

// asInts is s as a []int, the same elements.
func asInts(s []int64) []int {
	return unsafe.Slice((*int)(unsafe.Pointer(unsafe.SliceData(s))), len(s))
}
