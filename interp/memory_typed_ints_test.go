package interp

import (
	"math"
	"math/bits"
	"slices"
	"strings"
	"testing"

	"github.com/go-blas/blas/lapack"
	"github.com/go-embedded-julia/julia/core"
)

// Int64, Int32 and Float32 join UInt8 and Float64 in the table of typed kinds
// (#81): each is a slice of its own element type behind the accessors.

var (
	memI64Type = memTypeOf(core.Int64Type)
	memI32Type = memTypeOf(core.Int32Type)
	memF32Type = memTypeOf(core.Float32Type)
)

// typedCase is one kind under test: its memory type, three distinct values, and
// the accessor that shares its store (nil for the kinds only Get and Set reach).
type typedCase[T comparable] struct {
	name    string
	typ     *core.DataType
	kind    memKind
	v       [3]T
	slice   func(m *Memory, lo, hi int) ([]T, bool)
	written func(m *Memory, lo, hi int) ([]T, bool)
}

// checkTypedKind runs every accessor of a typed memory of one kind: made from
// boxed values (a slot that is no T reads as zero), Get and Set, Slice and All
// as copies, CopyFrom as memmove, SetAll, the empty memory, Written refused,
// the shared slices, and the undo log through each way of writing.
func checkTypedKind[T comparable](t *testing.T, c typedCase[T]) {
	t.Helper()
	var zero T
	m := newMemory(c.typ, []any{c.v[0], undef, c.v[2]})
	if m.kind != c.kind || m.held() != c.kind || m.Len() != 3 {
		t.Fatalf("%s: kind %d, store %d, %d elements", c.name, m.kind, m.held(), m.Len())
	}
	if m.Get(0) != any(c.v[0]) || m.Get(1) != any(zero) || m.Get(2) != any(c.v[2]) {
		t.Fatalf("%s: made from boxed values: %v", c.name, m.All())
	}
	m.Set(1, c.v[1])
	if m.Get(1) != any(c.v[1]) {
		t.Errorf("%s: Set", c.name)
	}
	// Slice and All are copies of boxed values
	s := m.Slice(1, 3)
	s[0] = "x"
	if len(s) != 2 || m.Get(1) != any(c.v[1]) || len(m.All()) != 3 {
		t.Errorf("%s: Slice: %v, memory %v", c.name, s, m.All())
	}
	// CopyFrom, overlapping, as memmove: [v0 v1 v2] becomes [v0 v0 v1]
	m.CopyFrom(1, m, 0, 2)
	if m.Get(0) != any(c.v[0]) || m.Get(1) != any(c.v[0]) || m.Get(2) != any(c.v[1]) {
		t.Errorf("%s: CopyFrom: %v", c.name, m.All())
	}
	m.SetAll([]any{c.v[2], "not a number"})
	if m.Len() != 2 || m.Get(0) != any(c.v[2]) || m.Get(1) != any(zero) {
		t.Errorf("%s: SetAll: %v", c.name, m.All())
	}
	if e := newMemory(c.typ, nil); e.kind != c.kind || e.Len() != 0 || e.held() != c.kind {
		t.Errorf("%s: an empty typed memory: kind %d, store %d", c.name, e.kind, e.held())
	}
	// Written is for boxed memories
	func() {
		defer func() {
			if r := recover(); r == nil || !strings.Contains(r.(string), "typed Memory") {
				t.Errorf("%s: Written of a typed memory: %v", c.name, r)
			}
		}()
		newMemoryN(c.typ, 1).Written(0, 1)
	}()
	// the slice that shares the store, and the one that logs the write
	if c.slice != nil {
		m = newMemory(c.typ, []any{c.v[0], c.v[1], c.v[2]})
		sh, ok := c.slice(m, 1, 3)
		if !ok || len(sh) != 2 || sh[0] != c.v[1] {
			t.Fatalf("%s: shared slice: %v %v", c.name, sh, ok)
		}
		sh[0] = c.v[2] // shares the store
		if m.Get(1) != any(c.v[2]) {
			t.Errorf("%s: the slice does not share the store", c.name)
		}
		if w, ok := c.written(m, 0, 1); !ok || len(w) != 1 {
			t.Errorf("%s: written slice: %v %v", c.name, w, ok)
		}
		// a boxed memory and a memory of another kind have none
		for _, o := range []*Memory{newMemory(memAnyType, []any{c.v[0]}), newMemoryN(memUInt8Type, 1)} {
			if _, ok := c.slice(o, 0, 1); ok {
				t.Errorf("%s: a slice of a memory of kind %d", c.name, o.kind)
			}
			if _, ok := c.written(o, 0, 1); ok {
				t.Errorf("%s: a written slice of a memory of kind %d", c.name, o.kind)
			}
		}
	}
	// the undo log: Set, the written slice, CopyFrom and SetAll are each put back
	vm := New()
	l := vm.undo
	m = newMemory(c.typ, []any{c.v[0], c.v[1], c.v[2]})
	m.undo = l
	l.on = true
	m.Set(0, c.v[2])
	if c.written != nil {
		if w, ok := c.written(m, 1, 3); ok {
			w[0], w[1] = c.v[0], c.v[0]
		}
	}
	m.CopyFrom(2, m, 0, 1)
	m.SetAll([]any{c.v[1]})
	l.on = false
	for i := len(l.entries) - 1; i >= 0; i-- {
		l.entries[i].undo()
	}
	if got := m.All(); !slices.Equal(got, []any{c.v[0], c.v[1], c.v[2]}) {
		t.Errorf("%s: after the undo: %v", c.name, got)
	}
}

func TestTypedMemoryIntsAndFloat32(t *testing.T) {
	checkTypedKind(t, typedCase[int64]{"Int64", memI64Type, kindI64, [3]int64{math.MinInt64, -1, math.MaxInt64},
		func(m *Memory, lo, hi int) ([]int64, bool) { return m.Int64s(lo, hi) },
		func(m *Memory, lo, hi int) ([]int64, bool) { return m.WrittenInt64s(lo, hi) }})
	checkTypedKind(t, typedCase[int32]{"Int32", memI32Type, kindI32, [3]int32{math.MinInt32, 7, math.MaxInt32}, nil, nil})
	checkTypedKind(t, typedCase[float32]{"Float32", memF32Type, kindF32, [3]float32{-0, math.MaxFloat32, 1.5},
		func(m *Memory, lo, hi int) ([]float32, bool) { return m.Float32s(lo, hi) },
		func(m *Memory, lo, hi int) ([]float32, bool) { return m.WrittenFloat32s(lo, hi) }})
}

// A Memory{Float32} keeps every bit: -0.0, a NaN with a payload, an infinity.
func TestTypedMemoryFloat32Bits(t *testing.T) {
	negZero := math.Float32frombits(0x8000_0000)
	payload := math.Float32frombits(0x7fc0_0001)
	m := newMemory(memF32Type, []any{negZero, payload, float32(math.Inf(-1))})
	for i, want := range []uint32{0x8000_0000, 0x7fc0_0001, 0xff80_0000} {
		if got := math.Float32bits(m.Get(i).(float32)); got != want {
			t.Errorf("element %d: bits %#x, want %#x", i, got, want)
		}
	}
}

// Int8, Int16, UInt16, UInt32, UInt64 and Bool have a store of their own too,
// reached through Get and Set only (#81): each extreme of the type survives.
func TestTypedMemorySmallIntsAndBool(t *testing.T) {
	checkTypedKind(t, typedCase[int8]{"Int8", memTypeOf(core.Int8Type), kindI8, [3]int8{math.MinInt8, -1, math.MaxInt8}, nil, nil})
	checkTypedKind(t, typedCase[int16]{"Int16", memTypeOf(core.Int16Type), kindI16, [3]int16{math.MinInt16, 300, math.MaxInt16}, nil, nil})
	checkTypedKind(t, typedCase[uint16]{"UInt16", memTypeOf(core.UInt16Type), kindU16, [3]uint16{1, 0x8000, math.MaxUint16}, nil, nil})
	checkTypedKind(t, typedCase[uint32]{"UInt32", memTypeOf(core.UInt32Type), kindU32, [3]uint32{1, 0x8000_0000, math.MaxUint32}, nil, nil})
	checkTypedKind(t, typedCase[uint64]{"UInt64", memTypeOf(core.UInt64Type), kindU64, [3]uint64{1, 1 << 63, math.MaxUint64}, nil, nil})
	// a Bool has two values: the third repeats one, so that CopyFrom still shows
	checkTypedKind(t, typedCase[bool]{"Bool", memTypeOf(core.BoolType), kindBool, [3]bool{true, false, true}, nil, nil})
}

// Get and Slice of a small kind read its own store. The boxed store of the
// memory is filled by hand with a decoy (no constructor does it), so a case
// that no longer matches its kind reads the decoy, and an assertion says so,
// instead of an index out of range in a nil elems that would hide what the
// case is for.
func TestTypedMemorySmallKindsReadTheirStore(t *testing.T) {
	for _, c := range []struct {
		name string
		typ  *core.DataType
		v    []any
	}{
		{"Int8", core.Int8Type, []any{int8(math.MinInt8), int8(math.MaxInt8)}},
		{"Int16", core.Int16Type, []any{int16(math.MinInt16), int16(math.MaxInt16)}},
		{"UInt16", core.UInt16Type, []any{uint16(1), uint16(math.MaxUint16)}},
		{"UInt32", core.UInt32Type, []any{uint32(1), uint32(math.MaxUint32)}},
		{"UInt64", core.UInt64Type, []any{uint64(1), uint64(math.MaxUint64)}},
		{"Bool", core.BoolType, []any{true, false}},
	} {
		m := newMemory(memTypeOf(c.typ), c.v)
		m.elems = []any{"decoy", "decoy"}
		for i, want := range c.v {
			if got := m.Get(i); got != want {
				t.Errorf("%s: Get(%d) = %v, want %v", c.name, i, got, want)
			}
		}
		if got := m.Slice(0, 2); !slices.Equal(got, c.v) {
			t.Errorf("%s: Slice = %v, want %v", c.name, got, c.v)
		}
	}
}

// Julia code reads and writes the six kinds through Base's Array: a zeroed
// memory, an extreme stored and read back, a copy and a sum.
func TestTypedMemorySmallKindsOnBase(t *testing.T) {
	k := baseKernel(t)
	evalOK(t, k, "a = zeros(Int8, 3); a[2] = typemin(Int8); a", "Int8[0, -128, 0]")
	evalOK(t, k, "b = fill(typemax(Int16), 2); copy(b)", "Int16[32767, 32767]")
	evalOK(t, k, "c = UInt16[1, 0xffff]; c[1] + c[2]", "0x0000")
	evalOK(t, k, "d = UInt32[7, typemax(UInt32)]; d[end]", "0xffffffff")
	evalOK(t, k, "e = UInt64[1, 2, 3]; sum(e)", "0x0000000000000006")
	evalOK(t, k, "f = falses(0); g = Bool[true, false, true]; count(g)", "2")
	evalOK(t, k, "h = Vector{Bool}(undef, 2); fill!(h, true); h", "Bool[1, 1]")
	for _, name := range []string{"a", "b", "c", "d", "e", "g", "h"} {
		arr, _ := k.global(name)
		if m := arr.(*Struct).Fields[0].(*MemoryRef).Mem; m.kind == kindAny || m.held() != m.kind {
			t.Errorf("%s: kind %d, store %d", name, m.kind, m.held())
		}
	}
}

// The kinds are distinct: a UInt64 memory holding 2^63 is no Int64 one, a Bool
// memory is no UInt8 one, and a value of the wrong Go type is refused by Set,
// as memoryrefset! has refused it before (a typeassert panic, not a silent
// conversion).
func TestTypedMemorySmallKindsAreDistinct(t *testing.T) {
	u := newMemory(memTypeOf(core.UInt64Type), []any{uint64(1 << 63)})
	if _, ok := u.Int64s(0, 1); ok {
		t.Error("a UInt64 memory answers Int64s")
	}
	if u.Get(0) != any(uint64(1<<63)) {
		t.Errorf("UInt64: %v", u.Get(0))
	}
	b := newMemory(memTypeOf(core.BoolType), []any{true})
	if _, ok := b.Bytes(0, 1); ok {
		t.Error("a Bool memory answers Bytes")
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("Set of an Int64 into an Int8 memory")
			}
		}()
		newMemoryN(memTypeOf(core.Int8Type), 1).Set(0, int64(1))
	}()
}

// Mutation check: an Int64 memory that falls back to boxing, whatever the cause
// (Int64 dropped from typedKinds, a pivot read that boxes again), allocates one
// object per element here.
func TestInt64MemoryDoesNotBox(t *testing.T) {
	const n = 4096
	k := bootKernel(t, KernelOptions{})
	xs := make([]int64, n)
	for i := range xs {
		xs[i] = int64(i) + 1000 // past the values Go boxes for free
	}
	if err := k.Set("v", xs); err != nil {
		t.Fatal(err)
	}
	arr, _ := k.global("v")
	if m := arr.(*Struct).Fields[0].(*MemoryRef).Mem; m.kind != kindI64 || m.held() != kindI64 {
		t.Fatalf("the vector's memory has kind %d", m.kind)
	}
	if got, _, _ := k.Get("v"); !slices.Equal(got.([]int64), xs) {
		t.Fatal("Get after Set")
	}
	if a := testing.AllocsPerRun(5, func() { k.Set("big", xs) }); a > 40 {
		t.Errorf("Set of %d Int64 allocates %v times", n, a)
	}
	if a := testing.AllocsPerRun(5, func() { k.Get("big") }); a > 40 {
		t.Errorf("Get of %d Int64 allocates %v times", n, a)
	}
	// a Matrix, with every extreme of the type
	ys := []int64{math.MinInt64, -1, 0, 1, math.MaxInt64, 255}
	if err := k.Set("w", Matrix[int64]{Rows: 2, Cols: 3, Data: ys}); err != nil {
		t.Fatal(err)
	}
	if g, _, _ := k.Get("w"); !slices.Equal(g.(Matrix[int64]).Data, ys) {
		t.Errorf("Matrix[int64] roundtrip: %v", g)
	}
	// the pivots of a LAPACK call are the live store: no copy, no box
	vm := New()
	pv, m := pivotArray(vm, make([]int64, n))
	p, err := pivotArg(pv, n)
	if err != nil {
		t.Fatal(err)
	}
	// (a 32-bit int cannot alias an int64: pivots_32.go copies, and allocates)
	a := testing.AllocsPerRun(5, func() {
		ipiv, flush := p.out()
		for i := range ipiv {
			ipiv[i] = i + 1000
		}
		flush()
		_ = p.read()
	})
	if bits.UintSize == 64 && a != 0 {
		t.Errorf("the pivots allocate %v times", a)
	}
	if v, _ := m.Int64s(0, n); v[n-1] != n-1+1000 {
		t.Errorf("the write went elsewhere: %d", v[n-1])
	}
	// NULL pivots are empty
	np, _ := pivotArg(&Pointer{Type: vm.ptrType(core.Int64Type)}, 3)
	if ipiv, flush := np.out(); ipiv != nil || np.read() != nil {
		t.Error("NULL pivots are not empty")
	} else {
		flush()
	}
}

// Mutation check of the shim: dgetrf on a Memory{Float64} with Int64 pivots
// allocates what go-blas does called directly, plus a few objects, where boxed
// pivots add one per pivot (comment 7080368715 of #81).
func TestGetrfShimAllocatesLikeDirect(t *testing.T) {
	const n = 256
	vm := New()
	a0 := benchDominant(n)
	pa, ma := blasArray(vm, a0, 0)
	live, _ := ma.Float64s(0, n*n)
	pv, mp := pivotArray(vm, make([]int64, n))
	nn, info := blasRef(vm, int64(n)), blasRef(vm, int64(0))
	args := []any{nn, nn, pa, nn, pv, info}
	shim := blasShim(vm, "dgetrf_64_")
	x, ipiv := make([]float64, n*n), make([]int, n)
	direct := testing.AllocsPerRun(5, func() {
		copy(x, a0)
		lapack.Dgetrf(n, n, x, n, ipiv)
	})
	viaShim := testing.AllocsPerRun(5, func() {
		copy(live, a0)
		if _, err := shim(vm, args); err != nil {
			t.Fatal(err)
		}
	})
	if viaShim > direct+64 {
		t.Errorf("the shim allocates %v times, go-blas directly %v", viaShim, direct)
	}
	if got := pivotElems(mp); !slices.Equal(got, ipiv) {
		t.Errorf("the shim's pivots differ from go-blas's")
	}
	if v, _ := mp.Int64s(0, n); mp.kind != kindI64 || v[0] != int64(ipiv[0]) {
		t.Errorf("the pivots are not in the typed store")
	}
}

// The writes of a single-precision BLAS call to an image's Float32 memory go in
// place and are logged, then undone.
func TestTypedMemoryFloat32BlasUndo(t *testing.T) {
	vm := New()
	l := vm.undo
	y := newMemory(memF32Type, []any{float32(1), float32(1), float32(1)})
	y.undo = l
	x, _ := blasArray(vm, []float32{1, 2, 3}, 0)
	py := &Pointer{Type: vm.ptrType(core.Float32Type), Target: y}
	l.on = true
	if _, err := blasShim(vm, "saxpy_64_")(vm, []any{blasRef(vm, int64(3)), blasRef(vm, float32(2)), x, blasRef(vm, int64(1)), py, blasRef(vm, int64(1))}); err != nil {
		t.Fatal(err)
	}
	l.on = false
	if f, _ := y.Float32s(0, 3); !slices.Equal(f, []float32{3, 5, 7}) {
		t.Fatalf("saxpy wrote %v", f)
	}
	for i := len(l.entries) - 1; i >= 0; i-- {
		l.entries[i].undo()
	}
	if f, _ := y.Float32s(0, 3); !slices.Equal(f, []float32{1, 1, 1}) {
		t.Errorf("the BLAS call was not undone: %v", f)
	}
}

// Each accessor of a store answers for its own kind only. A Memory that holds
// elements in the field of another kind (made by hand: no constructor does it)
// is refused, so a guard turned the wrong way round gives a slice here instead
// of a crash that would hide it.
func TestTypedAccessorsRefuseOtherKinds(t *testing.T) {
	other := newMemoryN(memTypeOf(core.Int64Type), 2)
	other.kind = kindAny
	if s, ok := other.Int64s(0, 2); ok || s != nil {
		t.Errorf("Int64s of another kind: %v %v", s, ok)
	}
	if s, ok := other.WrittenInt64s(0, 2); ok || s != nil {
		t.Errorf("WrittenInt64s of another kind: %v %v", s, ok)
	}
	other = newMemoryN(memTypeOf(core.Float32Type), 2)
	other.kind = kindAny
	if s, ok := other.Float32s(0, 2); ok || s != nil {
		t.Errorf("Float32s of another kind: %v %v", s, ok)
	}
	if s, ok := other.WrittenFloat32s(0, 2); ok || s != nil {
		t.Errorf("WrittenFloat32s of another kind: %v %v", s, ok)
	}
}

// pivots of a memory are its elements, in place; of no memory, none.
func TestPivotsViewTheStore(t *testing.T) {
	m := newMemory(memTypeOf(core.Int64Type), []any{int64(5), int64(6), int64(7)})
	if m.kind != kindI64 {
		t.Fatalf("kind %d", m.kind)
	}
	p := pivots{m, 1, 2}
	if r := p.read(); len(r) != 2 || r[0] != 6 || r[1] != 7 {
		t.Errorf("read: %v", r)
	}
	w, flush := p.out()
	if len(w) != 2 || w[0] != 6 {
		t.Fatalf("out: %v", w)
	}
	w[1] = 9
	flush()
	if m.Get(2) != any(int64(9)) {
		t.Errorf("a write through out is not in the store: %v", m.All())
	}
}

func TestPivotsOfNoMemory(t *testing.T) {
	var p pivots
	if p.read() != nil {
		t.Error("read of NULL")
	}
	w, flush := p.out()
	flush()
	if w != nil {
		t.Error("out of NULL")
	}
}
