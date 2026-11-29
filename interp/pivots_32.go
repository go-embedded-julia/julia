//go:build 386 || arm || mips || mipsle

package interp

// On an architecture whose int is narrower than an Int64 the pivots are copied
// in and out (pivots_64.go aliases the live store instead).

// read is the pivots as ints.
func (p pivots) read() []int {
	if p.mem == nil {
		return nil
	}
	s, _ := p.mem.Int64s(p.start, p.start+p.ext)
	out := make([]int, len(s))
	for i, v := range s {
		out[i] = int(v)
	}
	return out
}

// out is a buffer for the pivots a routine writes and the call that stores
// them as the elements of the array, through Memory.Set, which logs the old
// values for Kernel.Reset.
func (p pivots) out() ([]int, func()) {
	if p.mem == nil {
		return nil, func() {}
	}
	ipiv := p.read()
	return ipiv, func() {
		for i, v := range ipiv {
			p.mem.Set(p.start+i, int64(v))
		}
	}
}
