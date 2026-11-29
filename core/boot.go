package core

// The built-in types, created in the order of jl_init_types
// (jltypes.c:2950-3360) and base/boot.jl:248-274, plus the few Base types
// the tests name. Fields, layouts and methods come with the rest of M3.

var (
	AnyType          *DataType
	TypeTypeName     *TypeName
	TypeType         *UnionAll // Type{T} where T
	typeTypePrimary  *DataType // Type{T}, T free
	DataTypeType     *DataType
	TypeNameType     *DataType
	SymbolType       *DataType
	SimpleVectorType *DataType
	NothingType      *DataType
	TypeVarType      *DataType
	TypeofBottomType *DataType
	UnionAllType     *DataType
	UnionType        *DataType
	TypeofVarargType *DataType
	TupleTypeName    *TypeName
	AnyTupleType     *DataType
	EmptyTupleType   *DataType
	// NamedTupleType is Core.NamedTuple, NamedTupleTypeName its name
	NamedTupleType     *UnionAll
	NamedTupleTypeName *TypeName

	NumberType, RealType, AbstractFloatType, IntegerType, SignedType, UnsignedType *DataType
	Float16Type, Float32Type, Float64Type, BFloat16Type                            *DataType
	BoolType, AbstractCharType, CharType                                           *DataType
	Int8Type, UInt8Type, Int16Type, UInt16Type, Int32Type, UInt32Type              *DataType
	Int64Type, UInt64Type, Int128Type, UInt128Type                                 *DataType
	AbstractStringType, StringType, FunctionType, ModuleType, ExceptionType        *DataType

	AbstractArrayType, DenseArrayType, ArrayType, RefType, PtrType, PairType *UnionAll
	AddrSpaceType, GenericMemoryType, GenericMemoryRefType                   *UnionAll
	// CPU is the CPU address space, AddrSpace{Core}(0) (jltypes.c:3297-3298)
	CPU                                           *Instance
	ValType, SomeType, AbstractDictType, DictType *UnionAll
	MissingType                                   *DataType
)

// spec describes one built-in type.
type spec struct {
	module, name      string
	abstract, mutable bool
	singleton, isbits bool
	vars              []*TypeVar
	super             func(vars []any) any
	// fields are the field types of an immutable struct, in terms of vars
	fields func(vars []any) []any
}

// define creates a type from its spec and returns its wrapper.
func define(s spec) any {
	tn := &TypeName{Name: s.name, Module: s.module, Abstract: s.abstract, Mutable: s.mutable,
		Singleton: s.singleton, Isbits: s.isbits,
		// jl_new_datatype gives an immutable type made with field types
		// mayinlinealloc (datatype.c:954-955)
		MayInlineAlloc: !s.abstract && !s.mutable}
	params := make([]any, len(s.vars))
	for i, v := range s.vars {
		params[i] = v
	}
	if s.fields != nil {
		tn.Fields = s.fields(params)
	} else if s.singleton {
		// a singleton has no fields (Nothing.types === svec())
		tn.Fields = []any{}
	}
	dt := &DataType{Name: tn, Parameters: params, HasConcreteSubtype: true}
	tn.Primary = dt
	precomputeMemoized(dt, len(params) == 0)
	if s.super != nil {
		dt.Super = s.super(params).(*DataType)
	} else {
		dt.Super = AnyType
	}
	var w any = dt
	for i := len(s.vars) - 1; i >= 0; i-- {
		w = &UnionAll{Var: s.vars[i], Body: w}
	}
	tn.Wrapper = w
	return w
}

func tv(name string) *TypeVar { return &TypeVar{Name: name, LB: Bottom, UB: AnyType} }

// noFields is the field list of a type without fields: empty, which is not
// the absent list of a type whose fields core does not record.
func noFields([]any) []any { return []any{} }

func core0(name string, super *DataType, abstract bool) *DataType {
	return define(spec{module: "Core", name: name, abstract: abstract, super: func([]any) any { return super }}).(*DataType)
}

func primitive(name string, super *DataType) *DataType {
	d := define(spec{module: "Core", name: name, isbits: true, super: func([]any) any { return super }}).(*DataType)
	d.Name.Bits = primitiveBits[name]
	return d
}

// primitiveBits are the sizes boot.jl:255-274 and jl_init_types
// (jltypes.c:3146-3183) give the primitive types.
var primitiveBits = map[string]int{
	"Float16": 16, "Float32": 32, "Float64": 64, "BFloat16": 16, "Bool": 8, "Char": 32,
	"Int8": 8, "UInt8": 8, "Int16": 16, "UInt16": 16, "Int32": 32, "UInt32": 32,
	"Int64": 64, "UInt64": 64, "Int128": 128, "UInt128": 128,
}

func mustApply(tc any, params ...any) any {
	t, err := Apply(tc, params...)
	if err != nil {
		panic(err)
	}
	return t
}

// layout gives a built-in type its field names and types; a mismatch is a
// bug in this file.
func layout(d *DataType, names []Symbol, types ...any) {
	d.Name.FieldNames = names
	if err := d.SetFieldTypes(types); err != nil {
		panic(err)
	}
}

// fieldMask is n fields with those at the indices marked.
func fieldMask(n int, marked ...int) []bool {
	m := make([]bool, n)
	for _, i := range marked {
		m[i] = true
	}
	return m
}

func init() {
	anyTN := &TypeName{Name: "Any", Module: "Core", Abstract: true}
	AnyType = &DataType{Name: anyTN, HasConcreteSubtype: true}
	AnyType.Super = AnyType
	anyTN.Wrapper, anyTN.Primary = AnyType, AnyType
	precomputeMemoized(AnyType, true)

	TypeTypeName = &TypeName{Name: "Type", Module: "Core", Abstract: true}
	T := tv("T")
	typeTypePrimary = &DataType{Name: TypeTypeName, Super: AnyType, Parameters: []any{T}, HasConcreteSubtype: true}
	TypeTypeName.Primary = typeTypePrimary
	precomputeMemoized(typeTypePrimary, false)
	TypeType = &UnionAll{Var: T, Body: typeTypePrimary}
	TypeTypeName.Wrapper = TypeType

	DataTypeType = define(spec{module: "Core", name: "DataType", mutable: true, super: func([]any) any { return typeTypePrimary }}).(*DataType)
	TypeNameType = define(spec{module: "Core", name: "TypeName", mutable: true}).(*DataType)
	// Symbol and String have no fields (Symbol.types === svec())
	SymbolType = define(spec{module: "Core", name: "Symbol", mutable: true, fields: noFields}).(*DataType)
	// no fields (jltypes.c:3071)
	SimpleVectorType = define(spec{module: "Core", name: "SimpleVector", mutable: true,
		fields: func([]any) []any { return []any{} }}).(*DataType)
	NothingType = define(spec{module: "Core", name: "Nothing", singleton: true, isbits: true}).(*DataType)
	TypeVarType = define(spec{module: "Core", name: "TypeVar", mutable: true}).(*DataType)
	TypeofBottomType = define(spec{module: "Core", name: "TypeofBottom", singleton: true, super: func([]any) any { return typeTypePrimary }}).(*DataType)
	UnionAllType = define(spec{module: "Core", name: "UnionAll", super: func([]any) any { return typeTypePrimary }}).(*DataType)
	UnionType = define(spec{module: "Core", name: "Union", super: func([]any) any { return typeTypePrimary }}).(*DataType)
	TypeofVarargType = define(spec{module: "Core", name: "TypeofVararg"}).(*DataType)

	TupleTypeName = &TypeName{Name: "Tuple", Module: "Core", MayInlineAlloc: true}
	AnyTupleType = &DataType{Name: TupleTypeName, Super: AnyType, Parameters: []any{&Vararg{T: AnyType}}, HasConcreteSubtype: true}
	precomputeMemoized(AnyTupleType, false)
	AnyTupleType.IsConcrete = false
	AnyTupleType.MaybeSubtypeOfCache = false
	TupleTypeName.Wrapper, TupleTypeName.Primary = AnyTupleType, AnyTupleType

	TypeofBottomType.Super = mustApply(TypeType, Bottom).(*DataType)
	EmptyTupleType = instDatatypeInner(AnyTupleType, nil, nil, nil, false, 0).(*DataType)
	// jltypes.c:3742-3749: NamedTuple{names, T<:Tuple}, whose instances take
	// their fields from the parameters (namedTupleFields)
	NamedTupleType = define(spec{module: "Core", name: "NamedTuple",
		vars: []*TypeVar{tv("names"), {Name: "T", LB: Bottom, UB: AnyTupleType}}}).(*UnionAll)
	NamedTupleTypeName = NamedTupleType.Body.(*UnionAll).Body.(*DataType).Name
	// its body's parameters are free: no field types yet (namedTupleFields)
	NamedTupleType.Body.(*UnionAll).Body.(*DataType).ntTypes = []any{}

	NumberType = core0("Number", AnyType, true)
	RealType = core0("Real", NumberType, true)
	AbstractFloatType = core0("AbstractFloat", RealType, true)
	IntegerType = core0("Integer", RealType, true)
	SignedType = core0("Signed", IntegerType, true)
	UnsignedType = core0("Unsigned", IntegerType, true)
	Float16Type = primitive("Float16", AbstractFloatType)
	Float32Type = primitive("Float32", AbstractFloatType)
	Float64Type = primitive("Float64", AbstractFloatType)
	BFloat16Type = primitive("BFloat16", AbstractFloatType)
	BoolType = primitive("Bool", IntegerType)
	AbstractCharType = core0("AbstractChar", AnyType, true)
	CharType = primitive("Char", AbstractCharType)
	Int8Type = primitive("Int8", SignedType)
	UInt8Type = primitive("UInt8", UnsignedType)
	Int16Type = primitive("Int16", SignedType)
	UInt16Type = primitive("UInt16", UnsignedType)
	Int32Type = primitive("Int32", SignedType)
	UInt32Type = primitive("UInt32", UnsignedType)
	Int64Type = primitive("Int64", SignedType)
	UInt64Type = primitive("UInt64", UnsignedType)
	Int128Type = primitive("Int128", SignedType)
	UInt128Type = primitive("UInt128", UnsignedType)
	AbstractStringType = core0("AbstractString", AnyType, true)
	StringType = define(spec{module: "Core", name: "String", mutable: true, fields: noFields, super: func([]any) any { return AbstractStringType }}).(*DataType)
	FunctionType = core0("Function", AnyType, true)
	// no fields, its layout opaque (jltypes.c:3255-3257)
	ModuleType = define(spec{module: "Core", name: "Module", mutable: true,
		fields: func([]any) []any { return []any{} }}).(*DataType)
	ExceptionType = core0("Exception", AnyType, true)

	AbstractArrayType = define(spec{module: "Core", name: "AbstractArray", abstract: true,
		vars: []*TypeVar{tv("T"), tv("N")}}).(*UnionAll)
	DenseArrayType = define(spec{module: "Core", name: "DenseArray", abstract: true,
		vars:  []*TypeVar{tv("T"), tv("N")},
		super: func(v []any) any { return mustApply(AbstractArrayType, v...) }}).(*UnionAll)
	RefType = define(spec{module: "Core", name: "Ref", abstract: true, vars: []*TypeVar{tv("T")}}).(*UnionAll)
	PtrType = define(spec{module: "Core", name: "Ptr", isbits: true, vars: []*TypeVar{tv("T")},
		super: func(v []any) any { return mustApply(RefType, v...) }}).(*UnionAll)
	PtrType.Body.(*DataType).Name.Bits = 64 // sizeof(void*)*8 of the 64-bit julia this is

	// jltypes.c:3293-3365: the address space, memory and arrays over it
	AddrSpaceType = define(spec{module: "Core", name: "AddrSpace", isbits: true, vars: []*TypeVar{tv("Backend")}}).(*UnionAll)
	AddrSpaceType.Body.(*DataType).Name.Bits = 8
	CPU = &Instance{Type: mustApply(AddrSpaceType, CoreModule).(*DataType), Bits: "Core.CPU"}
	voidPtr := mustApply(PtrType, NothingType)
	GenericMemoryType = define(spec{module: "Core", name: "GenericMemory", mutable: true,
		vars:   []*TypeVar{tv("isatomic"), tv("T"), tv("addrspace")},
		super:  func(v []any) any { return mustApply(DenseArrayType, v[1], int64(1)) },
		fields: func(v []any) []any { return []any{Int64Type, voidPtr} }}).(*UnionAll)
	GenericMemoryType.Body.(*UnionAll).Body.(*UnionAll).Body.(*DataType).Name.FieldNames = []Symbol{"length", "ptr"}
	GenericMemoryRefType = define(spec{module: "Core", name: "GenericMemoryRef",
		vars:   []*TypeVar{tv("isatomic"), tv("T"), tv("addrspace")},
		super:  func(v []any) any { return mustApply(RefType, v[1]) },
		fields: func(v []any) []any { return []any{voidPtr, mustApply(GenericMemoryType, v...)} }}).(*UnionAll)
	GenericMemoryRefType.Body.(*UnionAll).Body.(*UnionAll).Body.(*DataType).Name.FieldNames = []Symbol{"ptr_or_offset", "mem"}
	ArrayType = define(spec{module: "Core", name: "Array", mutable: true,
		vars:  []*TypeVar{tv("T"), tv("N")},
		super: func(v []any) any { return mustApply(DenseArrayType, v...) },
		fields: func(v []any) []any {
			return []any{mustApply(GenericMemoryRefType, Symbol("not_atomic"), v[0], CPU),
				mustApply(AnyTupleType, &Vararg{T: Int64Type, N: v[1]})}
		}}).(*UnionAll)
	ArrayType.Body.(*UnionAll).Body.(*DataType).Name.FieldNames = []Symbol{"ref", "size"}
	PairType = define(spec{module: "Core", name: "Pair", vars: []*TypeVar{tv("A"), tv("B")},
		fields: func(v []any) []any { return v }}).(*UnionAll)

	ValType = define(spec{module: "Base", name: "Val", singleton: true, vars: []*TypeVar{tv("x")}}).(*UnionAll)
	SomeType = define(spec{module: "Base", name: "Some", vars: []*TypeVar{tv("T")},
		fields: func(v []any) []any { return v }}).(*UnionAll)
	MissingType = define(spec{module: "Base", name: "Missing", singleton: true, isbits: true}).(*DataType)
	AbstractDictType = define(spec{module: "Base", name: "AbstractDict", abstract: true,
		vars: []*TypeVar{tv("K"), tv("V")}}).(*UnionAll)
	DictType = define(spec{module: "Base", name: "Dict", mutable: true, vars: []*TypeVar{tv("K"), tv("V")},
		super: func(v []any) any { return mustApply(AbstractDictType, v...) }}).(*UnionAll)

	// the kinds' layouts, which refer to one another: DataType
	// (jltypes.c:2979-2996), TypeName (:3008-3030, its MethodCache field
	// typed Any here, that type being made after core), TypeVar (:3081-3084),
	// UnionAll (:3096-3099), Union (:3104-3107), with the field types julia
	// sets once the types they name exist ("complete builtin type
	// metadata", jltypes.c:3839-3855)
	typ := typeTypePrimary.Name.Wrapper
	layout(DataTypeType, []Symbol{"name", "super", "parameters", "types", "instance", "layout", "hash", "flags"},
		TypeNameType, DataTypeType, SimpleVectorType, SimpleVectorType, AnyType, voidPtr, Int32Type, UInt16Type)
	layout(TypeNameType, []Symbol{"name", "module", "singletonname", "names", "atomicfields", "constfields",
		"wrapper", "Typeofwrapper", "cache", "linearcache", "partial", "hash", "max_args", "n_uninitialized",
		"flags", "cache_entry_count", "max_methods", "constprop_heuristic"},
		SymbolType, ModuleType, SymbolType, SimpleVectorType, voidPtr, voidPtr, typ,
		typ, SimpleVectorType, AnyType, AnyType, Int64Type, Int32Type, Int32Type, UInt8Type, UInt8Type, UInt8Type, UInt8Type)
	// typename_constfields and typename_atomicfields (jltypes.c:3014-3015)
	TypeNameType.Name.ConstFields = fieldMask(18, 0, 1, 3, 6, 11, 13, 14)
	TypeNameType.Name.AtomicFields = fieldMask(18, 7, 8, 9, 12, 15)
	layout(TypeVarType, []Symbol{"name", "lb", "ub"}, SymbolType, AnyType, AnyType)
	layout(UnionAllType, []Symbol{"var", "body"}, TypeVarType, AnyType)
	layout(UnionType, []Symbol{"a", "b"}, AnyType, AnyType)
	// T and N, neither of which need be set (jltypes.c:3120-3123,
	// ninitialized 0)
	layout(TypeofVarargType, []Symbol{"T", "N"}, AnyType, AnyType)
	TypeofVarargType.Name.NUninitialized = 2
	// julia clears mayinlinealloc of these by hand (jltypes.c:3102, 3110, 3126)
	UnionAllType.Name.MayInlineAlloc = false
	UnionType.Name.MayInlineAlloc = false
	TypeofVarargType.Name.MayInlineAlloc = false

	buildStatics()
	weakCaches.Store(true)
}
