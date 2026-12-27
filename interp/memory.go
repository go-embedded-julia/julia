package interp

import (
	"fmt"
	"math"

	"github.com/go-embedded-julia/julia/core"
	"github.com/go-embedded-julia/julia/expr"
)

// GenericMemory and GenericMemoryRef, the storage under Array since julia
// 1.11 (genericmemory.c; the builtins of builtins.c:1711-1960). Elements are
// held boxed whatever their type: a slot never assigned holds undef, where
// julia's pointer slots hold NULL; a slot of a primitive or singleton
// element type starts at its zero value, as julia's zero-initialised
// memory reads.

// Memory is a GenericMemory{kind, T, addrspace} instance. Its elements are
// reached through Len, Get, Set, Slice and All, and made by newMemory: nothing
// but this file names the field that holds them, so that the representation
// (today a []any of boxed values) can change one element type at a time
// (#81). TestMemoryStoreIsPrivate keeps it so.
type Memory struct {
	Type  *core.DataType
	elems []any
	// u8 holds the elements of a memory whose kind is kindU8, and elems is
	// then nil
	u8 []uint8
	// floats holds those of a memory whose kind is kindF64
	floats []float64
	// i64s, i32s and f32s hold those of the kinds kindI64, kindI32 and kindF32
	i64s []int64
	i32s []int32
	f32s []float32
	// i8s, i16s, u16s, u32s, u64s and bools hold those of the kinds kindI8,
	// kindI16, kindU16, kindU32, kindU64 and kindBool
	i8s   []int8
	i16s  []int16
	u16s  []uint16
	u32s  []uint32
	u64s  []uint64
	bools []bool
	kind  memKind
	id    uint64 // its object id (objectid.go)
	// undo is the log of the VM that loaded this memory from an image, nil for
	// a memory a cell made (undo.go).
	undo *undoLog
}

// memKind is how a Memory stores its elements: boxed, or in a slice of its
// own element type (#81). A typed kind has no undef slot: a primitive element
// starts at zero, as julia's zero-initialised memory reads.
type memKind uint8

const (
	kindAny  memKind = iota // []any, the boxed values
	kindU8                  // []uint8
	kindF64                 // []float64
	kindI64                 // []int64
	kindI32                 // []int32
	kindF32                 // []float32
	kindI8                  // []int8
	kindI16                 // []int16
	kindU16                 // []uint16
	kindU32                 // []uint32
	kindU64                 // []uint64
	kindBool                // []bool
)

// typedKinds is the table of element types that have a typed store. Adding a
// type is one line here and one field, one case in each of the methods below
// that switch on the kind; the sites that move values in bulk (Bytes,
// Float64s, Int64s, Float32s) then reach it; every other site goes through Get
// and Set and needs no change. It is the one place that says which kinds are
// typed (TestTypedKinds).
var typedKinds = map[any]memKind{
	core.UInt8Type:   kindU8,
	core.Float64Type: kindF64,
	core.Int64Type:   kindI64,
	core.Int32Type:   kindI32,
	core.Float32Type: kindF32,
	core.Int8Type:    kindI8,
	core.Int16Type:   kindI16,
	core.UInt16Type:  kindU16,
	core.UInt32Type:  kindU32,
	core.UInt64Type:  kindU64,
	core.BoolType:    kindBool,
}

// memKindOf is the kind of the memory type t.
func memKindOf(t *core.DataType) memKind {
	if t != nil && len(t.Parameters) == 3 {
		return typedKinds[t.Parameters[1]]
	}
	return kindAny
}

// held is the kind of the store a memory holds: the one slice that is not nil.
// Only the tests ask (TestTypedKinds): it must be the kind.
func (m *Memory) held() memKind {
	switch {
	case m.u8 != nil:
		return kindU8
	case m.floats != nil:
		return kindF64
	case m.i64s != nil:
		return kindI64
	case m.i32s != nil:
		return kindI32
	case m.f32s != nil:
		return kindF32
	case m.i8s != nil:
		return kindI8
	case m.i16s != nil:
		return kindI16
	case m.u16s != nil:
		return kindU16
	case m.u32s != nil:
		return kindU32
	case m.u64s != nil:
		return kindU64
	case m.bools != nil:
		return kindBool
	}
	return kindAny
}

// unboxed is es as a slice of T: a slot that does not hold a T (undef) reads as
// zero.
func unboxed[T any](es []any) []T {
	out := make([]T, len(es))
	for i, e := range es {
		out[i], _ = e.(T)
	}
	return out
}

// boxed is the elements of s, each boxed.
func boxed[T any](s []T) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}

// newMemory is a Memory of type t holding elems, which it takes over: a typed
// kind copies them into its own slice (a slot that does not hold the element
// type, undef, reads as zero).
func newMemory(t *core.DataType, elems []any) *Memory {
	m := &Memory{Type: t, kind: memKindOf(t)}
	switch m.kind {
	case kindU8:
		m.u8 = unboxed[uint8](elems)
	case kindF64:
		m.floats = unboxed[float64](elems)
	case kindI64:
		m.i64s = unboxed[int64](elems)
	case kindI32:
		m.i32s = unboxed[int32](elems)
	case kindF32:
		m.f32s = unboxed[float32](elems)
	case kindI8:
		m.i8s = unboxed[int8](elems)
	case kindI16:
		m.i16s = unboxed[int16](elems)
	case kindU16:
		m.u16s = unboxed[uint16](elems)
	case kindU32:
		m.u32s = unboxed[uint32](elems)
	case kindU64:
		m.u64s = unboxed[uint64](elems)
	case kindBool:
		m.bools = unboxed[bool](elems)
	default:
		m.elems = elems
	}
	return m
}

// newMemoryN is a Memory of type t and n elements, each the zero of the
// element type for a typed kind and nil otherwise: the caller fills the boxed
// kinds.
func newMemoryN(t *core.DataType, n int) *Memory {
	switch k := memKindOf(t); k {
	case kindU8:
		return &Memory{Type: t, kind: k, u8: make([]uint8, n)}
	case kindF64:
		return &Memory{Type: t, kind: k, floats: make([]float64, n)}
	case kindI64:
		return &Memory{Type: t, kind: k, i64s: make([]int64, n)}
	case kindI32:
		return &Memory{Type: t, kind: k, i32s: make([]int32, n)}
	case kindF32:
		return &Memory{Type: t, kind: k, f32s: make([]float32, n)}
	case kindI8:
		return &Memory{Type: t, kind: k, i8s: make([]int8, n)}
	case kindI16:
		return &Memory{Type: t, kind: k, i16s: make([]int16, n)}
	case kindU16:
		return &Memory{Type: t, kind: k, u16s: make([]uint16, n)}
	case kindU32:
		return &Memory{Type: t, kind: k, u32s: make([]uint32, n)}
	case kindU64:
		return &Memory{Type: t, kind: k, u64s: make([]uint64, n)}
	case kindBool:
		return &Memory{Type: t, kind: k, bools: make([]bool, n)}
	}
	return &Memory{Type: t, elems: make([]any, n)}
}

// Len is the number of elements.
func (m *Memory) Len() int {
	switch m.kind {
	case kindU8:
		return len(m.u8)
	case kindF64:
		return len(m.floats)
	case kindI64:
		return len(m.i64s)
	case kindI32:
		return len(m.i32s)
	case kindF32:
		return len(m.f32s)
	case kindI8:
		return len(m.i8s)
	case kindI16:
		return len(m.i16s)
	case kindU16:
		return len(m.u16s)
	case kindU32:
		return len(m.u32s)
	case kindU64:
		return len(m.u64s)
	case kindBool:
		return len(m.bools)
	}
	return len(m.elems)
}

// Get is element i (0-based), as it is stored: undef for a boxed slot never
// assigned. A typed element is boxed to be returned (a Float64 or an Int64
// allocates unless it is small; a UInt8 does not).
func (m *Memory) Get(i int) any {
	switch m.kind {
	case kindU8:
		return m.u8[i]
	case kindF64:
		return m.floats[i]
	case kindI64:
		return m.i64s[i]
	case kindI32:
		return m.i32s[i]
	case kindF32:
		return m.f32s[i]
	case kindI8:
		return m.i8s[i]
	case kindI16:
		return m.i16s[i]
	case kindU16:
		return m.u16s[i]
	case kindU32:
		return m.u32s[i]
	case kindU64:
		return m.u64s[i]
	case kindBool:
		return m.bools[i]
	}
	return m.elems[i]
}

// Set stores v as element i.
func (m *Memory) Set(i int, v any) {
	if l := m.undo; l != nil && l.on {
		l.recordElem(m, i)
	}
	switch m.kind {
	case kindU8:
		m.u8[i] = v.(uint8)
	case kindF64:
		m.floats[i] = v.(float64)
	case kindI64:
		m.i64s[i] = v.(int64)
	case kindI32:
		m.i32s[i] = v.(int32)
	case kindF32:
		m.f32s[i] = v.(float32)
	case kindI8:
		m.i8s[i] = v.(int8)
	case kindI16:
		m.i16s[i] = v.(int16)
	case kindU16:
		m.u16s[i] = v.(uint16)
	case kindU32:
		m.u32s[i] = v.(uint32)
	case kindU64:
		m.u64s[i] = v.(uint64)
	case kindBool:
		m.bools[i] = v.(bool)
	default:
		m.elems[i] = v
	}
}

// Slice is elements lo to hi (exclusive), to read. A boxed memory answers a
// slice that shares the store, so that the code that searches or moves runs of
// elements (the tables of IdDict and IdSet) works in place on a memory it made;
// a typed memory answers a copy, and a write through it is lost: write through
// Set, Written or Bytes.
func (m *Memory) Slice(lo, hi int) []any {
	switch m.kind {
	case kindU8:
		return boxed(m.u8[lo:hi])
	case kindF64:
		return boxed(m.floats[lo:hi])
	case kindI64:
		return boxed(m.i64s[lo:hi])
	case kindI32:
		return boxed(m.i32s[lo:hi])
	case kindF32:
		return boxed(m.f32s[lo:hi])
	case kindI8:
		return boxed(m.i8s[lo:hi])
	case kindI16:
		return boxed(m.i16s[lo:hi])
	case kindU16:
		return boxed(m.u16s[lo:hi])
	case kindU32:
		return boxed(m.u32s[lo:hi])
	case kindU64:
		return boxed(m.u64s[lo:hi])
	case kindBool:
		return boxed(m.bools[lo:hi])
	}
	return m.elems[lo:hi]
}

// All is every element, as Slice(0, Len()).
func (m *Memory) All() []any { return m.Slice(0, m.Len()) }

// logRange records the old values of elements lo to hi for the undo log, when
// the memory is one the image holds (undo.go).
func (m *Memory) logRange(lo, hi int) {
	if l := m.undo; l != nil && l.on {
		l.recordRange(m, lo, hi)
	}
}

// Bytes is the elements lo to hi of a memory of UInt8 as a slice that shares
// the store, to read, and false for any other kind. A write through it is not
// logged: write through WrittenBytes.
func (m *Memory) Bytes(lo, hi int) ([]byte, bool) {
	if m.kind != kindU8 {
		return nil, false
	}
	return m.u8[lo:hi], true
}

// WrittenBytes is Bytes for a caller that is about to write the range: the old
// values are recorded first, when the memory is one the image holds (undo.go).
func (m *Memory) WrittenBytes(lo, hi int) ([]byte, bool) {
	if m.kind != kindU8 {
		return nil, false
	}
	m.logRange(lo, hi)
	return m.u8[lo:hi], true
}

// Float64s is the elements lo to hi of a memory of Float64 as a slice that
// shares the store, to read, and false for any other kind: what the BLAS and the
// Kernel's value table read, with no boxing. A write through it is not logged:
// write through WrittenFloat64s.
func (m *Memory) Float64s(lo, hi int) ([]float64, bool) {
	if m.kind != kindF64 {
		return nil, false
	}
	return m.floats[lo:hi], true
}

// WrittenFloat64s is Float64s for a caller that is about to write the range:
// the old values are recorded first, when the memory is one the image holds
// (undo.go).
func (m *Memory) WrittenFloat64s(lo, hi int) ([]float64, bool) {
	if m.kind != kindF64 {
		return nil, false
	}
	m.logRange(lo, hi)
	return m.floats[lo:hi], true
}

// Float32s is Float64s for a memory of Float32.
func (m *Memory) Float32s(lo, hi int) ([]float32, bool) {
	if m.kind != kindF32 {
		return nil, false
	}
	return m.f32s[lo:hi], true
}

// WrittenFloat32s is WrittenFloat64s for a memory of Float32.
func (m *Memory) WrittenFloat32s(lo, hi int) ([]float32, bool) {
	if m.kind != kindF32 {
		return nil, false
	}
	m.logRange(lo, hi)
	return m.f32s[lo:hi], true
}

// Int64s is Float64s for a memory of Int64: what the LAPACK pivots read.
func (m *Memory) Int64s(lo, hi int) ([]int64, bool) {
	if m.kind != kindI64 {
		return nil, false
	}
	return m.i64s[lo:hi], true
}

// WrittenInt64s is WrittenFloat64s for a memory of Int64.
func (m *Memory) WrittenInt64s(lo, hi int) ([]int64, bool) {
	if m.kind != kindI64 {
		return nil, false
	}
	m.logRange(lo, hi)
	return m.i64s[lo:hi], true
}

// Written is Slice for a caller that is about to write the range of a boxed
// memory: the old values are recorded first, when the memory is one the image
// holds (undo.go). A typed memory has none: see CopyFrom and the Written
// accessors of each kind.
func (m *Memory) Written(lo, hi int) []any {
	if m.kind != kindAny {
		panic("interp: Written of a typed Memory (use WrittenBytes, WrittenFloat64s, WrittenInt64s, WrittenFloat32s or CopyFrom)")
	}
	m.logRange(lo, hi)
	return m.elems[lo:hi]
}

// CopyFrom copies n elements of src from si to m from di, as memmove does: the
// two memories have one type, and may be one memory.
func (m *Memory) CopyFrom(di int, src *Memory, si, n int) {
	if m.kind == kindAny {
		copy(m.Written(di, di+n), src.Slice(si, si+n))
		return
	}
	m.logRange(di, di+n)
	switch m.kind {
	case kindU8:
		copy(m.u8[di:di+n], src.u8[si:si+n])
	case kindF64:
		copy(m.floats[di:di+n], src.floats[si:si+n])
	case kindI64:
		copy(m.i64s[di:di+n], src.i64s[si:si+n])
	case kindI32:
		copy(m.i32s[di:di+n], src.i32s[si:si+n])
	case kindF32:
		copy(m.f32s[di:di+n], src.f32s[si:si+n])
	case kindI8:
		copy(m.i8s[di:di+n], src.i8s[si:si+n])
	case kindI16:
		copy(m.i16s[di:di+n], src.i16s[si:si+n])
	case kindU16:
		copy(m.u16s[di:di+n], src.u16s[si:si+n])
	case kindU32:
		copy(m.u32s[di:di+n], src.u32s[si:si+n])
	case kindU64:
		copy(m.u64s[di:di+n], src.u64s[si:si+n])
	case kindBool:
		copy(m.bools[di:di+n], src.bools[si:si+n])
	}
}

// SetAll replaces the elements by es, which a boxed memory takes over and a
// typed one copies.
func (m *Memory) SetAll(es []any) {
	if l := m.undo; l != nil && l.on {
		l.recordAll(m)
	}
	switch m.kind {
	case kindU8:
		m.u8 = unboxed[uint8](es)
	case kindF64:
		m.floats = unboxed[float64](es)
	case kindI64:
		m.i64s = unboxed[int64](es)
	case kindI32:
		m.i32s = unboxed[int32](es)
	case kindF32:
		m.f32s = unboxed[float32](es)
	case kindI8:
		m.i8s = unboxed[int8](es)
	case kindI16:
		m.i16s = unboxed[int16](es)
	case kindU16:
		m.u16s = unboxed[uint16](es)
	case kindU32:
		m.u32s = unboxed[uint32](es)
	case kindU64:
		m.u64s = unboxed[uint64](es)
	case kindBool:
		m.bools = unboxed[bool](es)
	default:
		m.elems = es
	}
}

// MemoryRef is a GenericMemoryRef: a memory and the 0-based index of an
// element in it (ptr_or_offset, kept as an index whatever the layout).
type MemoryRef struct {
	Type *core.DataType
	Mem  *Memory
	Off  int
}

// DefaultMaxMemoryElems is the largest memory a new VM allocates.
const DefaultMaxMemoryElems = 1 << 24

func (vm *VM) bootMemory() {
	for name, fn := range map[expr.Symbol]func(*VM, []any) (any, error){
		"memorynew":            biMemorynew,
		"memoryrefnew":         biMemoryrefnew,
		"memoryrefoffset":      biMemoryrefoffset,
		"memoryrefget":         biMemoryrefget,
		"memoryrefset!":        biMemoryrefset,
		"memoryref_isassigned": biMemoryrefIsassigned,
	} {
		t := mustType("Core", "#"+string(name), vm.builtinType, false, nil, nil)
		vm.setCore(name, &Builtin{Name: name, Type: t, Fn: fn})
	}
	// the atomic read-modify-write builtins: atomic memory is not here yet
	for _, name := range []expr.Symbol{"memoryrefswap!", "memoryrefmodify!", "memoryrefreplace!", "memoryrefsetonce!"} {
		t := mustType("Core", "#"+string(name), vm.builtinType, false, nil, nil)
		vm.setCore(name, &Builtin{Name: name, Type: t, Fn: func(*VM, []any) (any, error) {
			return nil, fmt.Errorf("%w: %s", ErrUnsupported, name)
		}})
	}
}

// isMemoryType is jl_is_genericmemory_type.
func isMemoryType(t any) (*core.DataType, bool) {
	d, ok := t.(*core.DataType)
	return d, ok && d.Name == core.GenericMemoryType.Body.(*core.UnionAll).Body.(*core.UnionAll).Body.(*core.DataType).Name
}

// biMemorynew is jl_f_memorynew (builtins.c:1711-1719) over
// jl_alloc_genericmemory (genericmemory.c:55-102).
func biMemorynew(vm *VM, args []any) (any, error) {
	if err := vm.nargs("memorynew", args, 2, 2); err != nil {
		return nil, err
	}
	mt, ok := isMemoryType(args[0])
	if err := vm.typechk("memorynew", core.DataTypeType, args[0], ok); err != nil {
		return nil, err
	}
	n, ok := args[1].(int64)
	if err := vm.typechk("memorynew", core.Int64Type, args[1], ok); err != nil {
		return nil, err
	}
	kind, eltype := mt.Parameters[0], mt.Parameters[1]
	if kind != any(expr.Symbol("not_atomic")) && kind != any(expr.Symbol("atomic")) {
		return nil, vm.errorf("GenericMemory kind must be :not_atomic or :atomic")
	}
	if mt.Parameters[2] != any(core.CPU) {
		return nil, vm.errorf("GenericMemory addrspace must be Core.CPU")
	}
	// a memory type without a layout: one with a free element type
	// (genericmemory.c:87-88)
	if !mt.IsConcrete {
		return nil, vm.typeError("GenericMemory", "element type", core.TypeType, eltype)
	}
	if kind == any(expr.Symbol("atomic")) {
		return nil, fmt.Errorf("%w: atomic memory", ErrUnsupported)
	}
	if n == 0 {
		// the type's instance (genericmemory.c:57-58, 92-93)
		if m := vm.emptyMemory[mt]; m != nil {
			return m, nil
		}
		m := newMemory(mt, nil)
		vm.emptyMemory[mt] = m
		return m, nil
	}
	// a size that wraps size_t or overflows the byte count
	// (genericmemory.c:59-66): every element is boxed here, 8 bytes in C
	if n < 0 || n >= math.MaxInt64/8-1 {
		return nil, vm.exception(vm.tArgError, "invalid GenericMemory size: the number of elements is either negative or too large for system address width")
	}
	if n > int64(vm.MaxMemoryElems) {
		return nil, fmt.Errorf("%w: GenericMemory of %d elements (VM.MaxMemoryElems is %d)", ErrMemoryLimit, n, vm.MaxMemoryElems)
	}
	if vm.allocMax > 0 {
		if vm.allocs += n; vm.allocs > vm.allocMax {
			return nil, fmt.Errorf("%w: the cell allocated more than %d elements", ErrMemoryLimit, vm.allocMax)
		}
	}
	m := newMemoryN(mt, int(n))
	if m.kind == kindAny {
		zero := vm.zeroElem(eltype)
		for i := range m.elems {
			m.elems[i] = zero
		}
	}
	return m, nil
}

// zeroElem is what a zero-initialised slot of element type t reads: the
// zero of a primitive type, the instance of a singleton, undef for a slot
// that holds a reference.
func (vm *VM) zeroElem(t any) any {
	d, ok := t.(*core.DataType)
	if !ok || !d.IsConcrete {
		return undef
	}
	if v, ok := bitsValue(d, u128{}); ok {
		return v
	}
	if d == core.NothingType {
		return nil
	}
	if d.Name.Singleton {
		if v, err := vm.newStruct(d, nil); err == nil {
			return v
		}
	}
	return undef
}

// biMemoryrefnew is jl_f_memoryrefnew (builtins.c:1721-1760): a reference
// to a memory's first element, or one i-1 elements past a reference.
func biMemoryrefnew(vm *VM, args []any) (any, error) {
	if err := vm.nargs("memoryrefnew", args, 1, 3); err != nil {
		return nil, err
	}
	if len(args) == 1 {
		m, ok := args[0].(*Memory)
		if err := vm.typechk("memoryrefnew", core.GenericMemoryType, args[0], ok); err != nil {
			return nil, err
		}
		rt := must(core.Apply(core.GenericMemoryRefType, m.Type.Parameters...)).(*core.DataType)
		return &MemoryRef{Type: rt, Mem: m}, nil
	}
	r, ok := args[0].(*MemoryRef)
	if err := vm.typechk("memoryrefnew", core.GenericMemoryRefType, args[0], ok); err != nil {
		return nil, err
	}
	i, ok := args[1].(int64)
	if err := vm.typechk("memoryrefnew", core.Int64Type, args[1], ok); err != nil {
		return nil, err
	}
	if len(args) == 3 {
		_, ok := args[2].(bool)
		if err := vm.typechk("memoryrefnew", core.BoolType, args[2], ok); err != nil {
			return nil, err
		}
	}
	// size_t arithmetic, offset + (i - 1): an index below 1 steps back from
	// the offset, and is out of bounds only once it wraps below the memory's
	// start (builtins.c:1740-1745); _growbeg! steps back so
	if uint64(r.Off)+uint64(i-1) >= uint64(r.Mem.Len()) {
		return nil, vm.exception(vm.tBounds, r, args[1])
	}
	return &MemoryRef{Type: r.Type, Mem: r.Mem, Off: r.Off + int(i-1)}, nil
}

// biMemoryrefoffset is jl_f_memoryrefoffset (builtins.c:1762-1779).
func biMemoryrefoffset(vm *VM, args []any) (any, error) {
	if err := vm.nargs("memoryrefoffset", args, 1, 1); err != nil {
		return nil, err
	}
	r, ok := args[0].(*MemoryRef)
	// julia's check names the builtin memoryrefoffest
	if err := vm.typechk("memoryrefoffest", core.GenericMemoryRefType, args[0], ok); err != nil {
		return nil, err
	}
	return int64(r.Off + 1), nil
}

// memoryAccess is the argument and order checks the memoryref builtins
// share (builtins.c:1781-1856): ref, order and boundscheck at the given
// positions, the order being :not_atomic on non-atomic memory.
func (vm *VM) memoryAccess(name expr.Symbol, args []any, n, iorder int, what string, loading, storing bool) (*MemoryRef, error) {
	if err := vm.nargs(string(name), args, n, n); err != nil {
		return nil, err
	}
	r, ok := args[0].(*MemoryRef)
	if err := vm.typechk(name, core.GenericMemoryRefType, args[0], ok); err != nil {
		return nil, err
	}
	order, ok := args[iorder].(expr.Symbol)
	if err := vm.typechk(name, core.SymbolType, args[iorder], ok); err != nil {
		return nil, err
	}
	_, ok = args[iorder+1].(bool)
	if err := vm.typechk(name, core.BoolType, args[iorder+1], ok); err != nil {
		return nil, err
	}
	if order != "not_atomic" {
		if !validAtomicOrder(order, loading, storing) {
			return nil, vm.atomicError("invalid atomic ordering")
		}
		return nil, vm.atomicError(fmt.Sprintf("%s: non-atomic memory cannot be %s atomically", name, what))
	}
	return r, nil
}

// validAtomicOrder is jl_get_atomic_order (builtins.c:967-984) answering
// whether order is valid at all.
func validAtomicOrder(order expr.Symbol, loading, storing bool) bool {
	switch order {
	case "unordered":
		return loading != storing
	case "monotonic", "sequentially_consistent":
		return true
	case "acquire":
		return loading
	case "release":
		return storing
	case "acquire_release":
		return loading && storing
	}
	return false
}

// atomicError is jl_atomic_error (rtutils.c:181-186): a
// ConcurrencyViolationError once post_boot_hooks has found it.
func (vm *VM) atomicError(msg string) error {
	if vm.tAtomicError == nil {
		return vm.errorf("%s", msg)
	}
	return vm.exception(vm.tAtomicError, msg)
}

// biMemoryrefget is jl_f_memoryrefget (builtins.c:1781-1804) over
// jl_memoryrefget (genericmemory.c:379-423).
func biMemoryrefget(vm *VM, args []any) (any, error) {
	r, err := vm.memoryAccess("memoryrefget", args, 3, 1, "accessed", true, false)
	if err != nil {
		return nil, err
	}
	if r.Mem.Len() == 0 {
		return nil, vm.exception(vm.tBounds, r.Mem, int64(1))
	}
	v := r.Mem.Get(r.Off)
	if v == undef {
		return nil, vm.exception(vm.tUndefRef)
	}
	return v, nil
}

// biMemoryrefset is jl_f_memoryrefset (builtins.c:1806-1830) over
// jl_memoryrefset (genericmemory.c:445-).
func biMemoryrefset(vm *VM, args []any) (any, error) {
	r, err := vm.memoryAccess("memoryrefset!", args, 4, 2, "written", false, true)
	if err != nil {
		return nil, err
	}
	if r.Mem.Len() == 0 {
		return nil, vm.exception(vm.tBounds, r.Mem, int64(1))
	}
	eltype := r.Mem.Type.Parameters[1]
	if eltype != any(core.AnyType) && !vm.isa(args[1], eltype) {
		return nil, vm.typeError("memoryrefset!", "", eltype, args[1])
	}
	r.Mem.Set(r.Off, args[1])
	return args[1], nil
}

// biMemoryrefIsassigned is jl_f_memoryref_isassigned (builtins.c:1832-1856).
func biMemoryrefIsassigned(vm *VM, args []any) (any, error) {
	r, err := vm.memoryAccess("memoryref_isassigned", args, 3, 1, "accessed", true, false)
	if err != nil {
		return nil, err
	}
	if r.Mem.Len() == 0 {
		return false, nil
	}
	return r.Mem.Get(r.Off) != undef, nil
}
