// Package core holds Julia's type objects and the algorithms over them that
// the runtime needs before any code runs: construction and instantiation
// (a port of src/jltypes.c), identity (src/builtins.c, egal), and subtyping
// (src/subtype.c), all of julia 1.12.6.
//
// A Julia value that can appear as a type parameter is a Go value:
// *DataType, *Union, *UnionAll, *TypeVar, *Vararg, Bottom, an int64 (a
// Julia Int, as in Vararg{T,3}), an expr.Symbol, a bool, or any other
// comparable Go value standing for an isbits constant. Type objects are
// immutable once built. DataTypes whose parameters are free of type
// variables are interned, as julia's type cache interns them, so that
// pointer identity means what it means in julia (jltypes.c:2097-2141).
package core

import (
	"sort"
	"sync"
	"sync/atomic"
	"weak"

	"github.com/go-embedded-julia/julia/expr"
)

// TypeName is the part of a DataType shared by all its instances
// (jl_typename_t, julia.h:521-547).
type TypeName struct {
	Name   string
	Module string
	// ModuleRef is the module the runtime defined the type in, opaque to
	// core; nil for the types core makes itself, which name theirs
	ModuleRef any
	Abstract  bool
	Mutable   bool
	// Wrapper is the UnionAll over all parameters, or the DataType itself
	// when it has none (Vector's wrapper is Array{T,1} where T, not Array).
	Wrapper any
	// Primary is the DataType at the core of Wrapper, whose parameters are
	// the wrapper's type variables and whose Super refers to them.
	Primary *DataType
	// Singleton reports that instances have no fields and the type has an
	// instance (jl_is_datatype_singleton), for union sorting.
	Singleton bool
	// Isbits reports that instances are plain bits (jl_isbits), for union
	// sorting.
	Isbits bool

	// Fields are the field types of an immutable struct in terms of
	// Primary's parameters, for isbits; nil when it has none or is not one.
	Fields []any
	// FieldNames are the names of the fields (jl_typename_t.names), for
	// the types the runtime creates.
	FieldNames []Symbol
	// Bits is the size of a primitive type in bits, 0 for any other type.
	Bits int
	// AtomicFields and ConstFields mark a mutable struct's @atomic and
	// const fields by index (jl_typename_t.atomicfields, .constfields), nil
	// when none is.
	AtomicFields, ConstFields []bool
	// NUninitialized is how many trailing fields `new` may leave undefined
	// (jl_typename_t.n_uninitialized): the field count less the
	// constructor's minimum (datatype.c:898).
	NUninitialized int32
	// MayInlineAlloc is jl_typename_t.mayinlinealloc (julia.h:542): an
	// immutable type whose instances may be stored inline in another's
	// layout. A type gets it when it is made with field types
	// (datatype.c:954-955), and _typebody! decides it for the rest, clearing
	// it for a type that can reference itself (builtins.c:2254-2269); julia
	// clears it by hand for UnionAll, Union, TypeofVararg, GlobalRef and
	// DebugInfo (jltypes.c:3102, 3110, 3126, 3289, 3481).
	MayInlineAlloc bool

	// MaxArgs, CacheEntryCount, MaxMethods and ConstpropHeuristic are the
	// hints of jl_typename_t that Julia code sets and type inference reads
	// (an Int32 and three UInt8s), 0 when made (datatype.c:92-95).
	MaxArgs                                         atomic.Int32
	CacheEntryCount, MaxMethods, ConstpropHeuristic atomic.Uint32

	// typeofWrapper is Type{Wrapper}, cached on the name
	// (jltypes.c:1115-1120), held weakly like the type cache: a Type{W} of a
	// type of a dropped VM, cached on a name every VM shares, kept the image
	// (#130).
	typeofWrapper cacheEntry

	hash uint32

	// the type cache of the name: the types are held weakly, so that the cache
	// of a name every VM shares (Tuple, Type, Ref...) keeps no type of a VM
	// that has been dropped, and with it the module, the methods and the
	// whole image the type leads to (#130). gen counts the insertions, which
	// a compaction of dead entries does not.
	mu     sync.Mutex
	hashed map[uint32][]cacheEntry
	linear []cacheEntry
	gen    uint64
}

// cacheEntry is a type of a name's cache: held weakly, and strongly too for
// the types made while core initialises, which the table of statics is built
// from (weakCaches).
type cacheEntry struct {
	w    weak.Pointer[DataType]
	keep *DataType
}

// weakCaches is set when core has initialised: before it, a collection must
// not drop a cached type that the table of statics is about to name.
var weakCaches atomic.Bool

func newCacheEntry(dt *DataType) cacheEntry {
	e := cacheEntry{w: weak.Make(dt)}
	if !weakCaches.Load() {
		e.keep = dt
	}
	return e
}

// get is the type of the entry, nil when it has been collected.
func (e cacheEntry) get() *DataType {
	if e.keep != nil {
		return e.keep
	}
	return e.w.Value()
}

// liveTypes are the types of entries that have not been collected.
func liveTypes(entries []cacheEntry) []*DataType {
	var out []*DataType
	for _, e := range entries {
		if dt := e.get(); dt != nil {
			out = append(out, dt)
		}
	}
	return out
}

// DataType is a type with a name, a supertype and parameters
// (jl_datatype_t, julia.h:605-626), with the flags subtyping reads.
type DataType struct {
	Name       *TypeName
	Super      *DataType
	Parameters []any

	// hash is typekey_hash of the parameters, 0 when they do not hash
	// (jl_precompute_memoized_dt, jltypes.c:1885).
	hash uint32

	IsConcrete          bool
	HasFreeTypeVars     bool
	IsDispatchTuple     bool
	HasConcreteSubtype  bool
	MaybeSubtypeOfCache bool

	// ntNames and ntTypes are a NamedTuple instance's field names and types,
	// from its parameters (jltypes.c:2327-2373); nil for any other type.
	ntNames []Symbol
	ntTypes []any

	// instance is the type's instance (jl_datatype_t.instance) once the
	// interpreter has worked it out (CachedInstance); core only carries it.
	// Atomic: types are shared by every VM of the process.
	instance atomic.Pointer[instanceBox]
}

type instanceBox struct{ v any }

// Hash is jl_typename_t.hash: a hash of the module and the name, the same in
// every process (no address goes into it). A name nothing has hashed yet is
// hashed here without being stored, so that reading it races with nothing.
func (n *TypeName) Hash() uint32 {
	if h := n.hash; h != 0 {
		return h
	}
	return strHash(n.Module+"."+n.Name) | 1
}

// TypeofWrapper is Type{Wrapper}, cached on the name (jltypes.c:1115-1120), nil
// until the type is made.
func (n *TypeName) TypeofWrapper() *DataType {
	TypeTypeName.mu.Lock() // the lock cacheOrGet holds when it sets the field
	defer TypeTypeName.mu.Unlock()
	return n.typeofWrapper.get()
}

// SetTypeofWrapper caches dt as Type{Wrapper} when none is cached yet, and
// reports whether the name holds dt afterwards.
func (n *TypeName) SetTypeofWrapper(dt *DataType) bool {
	TypeTypeName.mu.Lock()
	defer TypeTypeName.mu.Unlock()
	cur := n.typeofWrapper.get()
	if cur == nil {
		n.typeofWrapper = newCacheEntry(dt)
		cur = dt
	}
	return cur == dt
}

// CachedTypes are the types interned under this name, by hash and then in the
// order they were made, then those that do not hash in that order.
func (n *TypeName) CachedTypes() []*DataType {
	n.mu.Lock()
	defer n.mu.Unlock()
	keys := make([]uint32, 0, len(n.hashed))
	for k := range n.hashed {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	var out []*DataType
	for _, k := range keys {
		out = append(out, liveTypes(n.hashed[k])...)
	}
	return append(out, liveTypes(n.linear)...)
}

// Intern is jl_cache_type_ (jltypes.c:1254-1280) for a type built outside
// instantiation (a loaded image): dt becomes the cached type of its name and
// parameters unless an equal one is already there, which is returned instead.
func Intern(dt *DataType) *DataType { return cacheOrGet(dt) }

// Hash is jl_datatype_t.hash: a hash of the name and the parameters, the same
// in every process; 0 when the parameters do not hash (a Union, or a type
// whose own hash failed: jl_precompute_memoized_dt).
func (d *DataType) Hash() uint32 { return d.hash }

// CachedInstance is the instance SetCachedInstance recorded, and whether
// one was: a recorded nil is the instance nothing.
func (d *DataType) CachedInstance() (any, bool) {
	if b := d.instance.Load(); b != nil {
		return b.v, true
	}
	return nil, false
}

// SetCachedInstance records v as d's instance; a type has one, so every
// caller records the same.
func (d *DataType) SetCachedInstance(v any) { d.instance.Store(&instanceBox{v}) }

// Union is Union{A, B} (jl_uniontype_t).
type Union struct{ A, B any }

// UnionAll is Body where Var (jl_unionall_t).
type UnionAll struct {
	Var  *TypeVar
	Body any
}

// TypeVar is a type variable with bounds LB <: Var <: UB (jl_tvar_t).
type TypeVar struct {
	Name   string
	LB, UB any
}

// Vararg is Vararg{T,N}; T and N are nil when absent (jl_vararg_t).
type Vararg struct{ T, N any }

// bottomType is the type of Bottom.
type bottomType struct{}

// Bottom is Union{}, the empty type.
var Bottom = &bottomType{}

func (*bottomType) String() string { return "Union{}" }

// Symbol is the Go value of a Julia Symbol.
type Symbol = expr.Symbol

// IsType reports jl_is_type: v is a DataType, Union, UnionAll or Bottom.
func IsType(v any) bool {
	switch v.(type) {
	case *DataType, *Union, *UnionAll, *bottomType:
		return true
	}
	return false
}

// IsKind reports jl_is_kind: v is one of DataType, Union, UnionAll,
// TypeofBottom (julia.h:1708-1712).
func IsKind(v any) bool {
	return v == any(DataTypeType) || v == any(UnionType) || v == any(UnionAllType) || v == any(TypeofBottomType)
}

// IsConcrete reports jl_is_concrete_type.
func IsConcrete(v any) bool {
	d, ok := v.(*DataType)
	return ok && d.IsConcrete
}

// IsTypeType reports jl_is_type_type: v is Type{T} for some T.
func IsTypeType(v any) bool {
	d, ok := v.(*DataType)
	return ok && d.Name == TypeTypeName
}

// IsTupleType reports jl_is_tuple_type.
func IsTupleType(v any) bool {
	d, ok := v.(*DataType)
	return ok && d.Name == TupleTypeName
}

// IsVaTuple reports jl_is_va_tuple: a tuple type whose last parameter is a
// Vararg.
func IsVaTuple(d *DataType) bool {
	n := len(d.Parameters)
	if n == 0 {
		return false
	}
	_, ok := d.Parameters[n-1].(*Vararg)
	return ok
}

// UnwrapUnionAll strips every leading UnionAll (jl_unwrap_unionall).
func UnwrapUnionAll(v any) any {
	for {
		u, ok := v.(*UnionAll)
		if !ok {
			return v
		}
		v = u.Body
	}
}

// RewrapUnionAll wraps t in the UnionAlls that lead u
// (jl_rewrap_unionall).
func RewrapUnionAll(t, u any) any {
	ua, ok := u.(*UnionAll)
	if !ok {
		return t
	}
	return TypeUnionAll(ua.Var, RewrapUnionAll(t, ua.Body))
}

// TParam0 is the first parameter of a DataType.
func (d *DataType) TParam0() any { return d.Parameters[0] }

// unwrapVararg is jl_unwrap_vararg: T, or Any when T is absent.
func unwrapVararg(v *Vararg) any {
	if v.T == nil {
		return AnyType
	}
	return v.T
}

type varargKind int

const (
	varargNone varargKind = iota
	varargInt
	varargBound
	varargUnbound
)

// kindOfVararg is jl_vararg_kind (julia_internal.h:1153-1163).
func kindOfVararg(v any) varargKind {
	vm, ok := v.(*Vararg)
	if !ok {
		return varargNone
	}
	if vm.N == nil {
		return varargUnbound
	}
	if _, ok := vm.N.(int64); ok {
		return varargInt
	}
	return varargBound
}

// varargLength is jl_vararg_length; N must be an Int.
func varargLength(v any) int64 { return v.(*Vararg).N.(int64) }

// TypeOf is jl_typeof for the values this package handles.
func TypeOf(v any) any {
	switch x := v.(type) {
	case *DataType:
		return DataTypeType
	case *Union:
		return UnionType
	case *UnionAll:
		return UnionAllType
	case *TypeVar:
		return TypeVarType
	case *TypeName:
		return TypeNameType
	case *Vararg:
		return TypeofVarargType
	case *bottomType:
		return TypeofBottomType
	case int64:
		return Int64Type
	case bool:
		return BoolType
	case Symbol:
		return SymbolType
	case *Instance:
		return x.Type
	case *Tuple:
		return x.Type
	case ModuleValue:
		return ModuleType
	case nil:
		return NothingType
	case int8:
		return Int8Type
	case int16:
		return Int16Type
	case int32:
		return Int32Type
	case uint8:
		return UInt8Type
	case uint16:
		return UInt16Type
	case uint32:
		return UInt32Type
	case uint64:
		return UInt64Type
	case float32:
		return Float32Type
	case float64:
		return Float64Type
	case expr.Char:
		return CharType
	case string:
		return StringType
	case Typed:
		return x.JuliaType()
	}
	return nil
}

// Typed is a value of the runtime that knows its Julia type: a struct, a
// pointer, a primitive value with no Go type of its own. jl_valid_type_param
// asks a type parameter's type whether it is isbits (builtins.c:1543), and
// T{x} takes any isbits x: nothing, 1.5, a Float16, an isbits struct.
type Typed interface{ JuliaType() any }

// Tuple is a tuple value: its type, a concrete Tuple type, and its
// elements. The interpreter's tuples are these; a tuple of symbols and
// isbits values is a valid type parameter (NamedTuple{(:a, :b)}).
type Tuple struct {
	Type  *DataType
	Elems []any
}

// Instance is a constant of a user-visible isbits or singleton type, as it
// appears in a type parameter (Val{:x} holds a Symbol; Val{nothing} holds
// the instance of Nothing).
type Instance struct {
	Type *DataType
	Bits string
}
