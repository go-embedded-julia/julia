// Package interp runs julia's lowered code: a port of src/interpreter.c of
// julia 1.12.6 (eval_value, eval_body and the method definition form) over
// the values of packages core and expr.
//
// A CodeInfo is prepared once (prepare.go) into statements whose operands
// are checked, then walked with a program counter (eval.go), as
// jl_interpret_toplevel_thunk and jl_fptr_interpret_call do. Only Core is
// here: Base's code does not run yet, and lowered code that reaches a Base
// function raises an UndefVarError naming it.
package interp

import (
	"fmt"
	"io"
	"io/fs"
	"reflect"
	"sync"
	"sync/atomic"
	"weak"

	"github.com/go-embedded-julia/julia/core"
	"github.com/go-embedded-julia/julia/core/dispatch"
	"github.com/go-embedded-julia/julia/expr"
)

// VM is one julia session: its world counter, its modules and the types the
// runtime creates.
type VM struct {
	world atomic.Uint64

	Core, Base, Main *Module
	modules          map[expr.Symbol]*Module
	// topModule is jl_top_module, the top module of every module without
	// an enclosing one. In julia it is Core (init.c:593) until a primary
	// Base sets itself (jl_set_istopmod). A VM that has not booted models
	// the Main of a running julia, whose top module is Base: there it is
	// the Base New makes, and Boot sets Core, as after julia's boot.jl.
	topModule *Module
	// baseModule is jl_base_module: the Base standard imports use, nil
	// from Boot until Base_compiler.jl's `module Base` (toplevel.c:177-180).
	// A VM that has not booted has the Base New makes.
	baseModule *Module

	// MaxDepth bounds the nesting of calls and of try blocks; past it a
	// call or an EnterNode raises StackOverflowError instead of exhausting
	// the Go stack.
	MaxDepth int
	depth    int

	// MaxSteps, when positive, bounds the statements one VM executes; past
	// it evaluation stops with ErrStepLimit. An embedder running untrusted
	// cells sets it: `while true end` is valid Julia.
	MaxSteps int64
	steps    int64

	// taskWorld is the world age of the running task (ct->world_age);
	// excStack its exception stack (jl_excstack_t), whose depth an
	// EnterNode records and :pop_exception restores.
	taskWorld uint64
	excStack  []any

	// funcs finds a generic function from its type, for jl_method_def.
	funcs map[*core.DataType]*Function
	// ctors are the constructors of each type this VM created: the methods
	// julia defines for Type{T}.
	ctors map[*core.TypeName]*dispatch.Table
	// others holds the methods of every other callee (Union{}, callable
	// structs), the callee's type first in each signature.
	others *dispatch.Table

	// shims are the Go functions ccalls reach (ccall.go), libShims those a
	// library-qualified ccall reaches, by library; sessions the lowering
	// state of each module code is evaluated in.
	shims    map[expr.Symbol]shim
	libShims map[string]map[expr.Symbol]shim
	// libCglobals are the C variables a library defines, by library
	// (cglobal((:name, lib), T))
	libCglobals map[string]map[expr.Symbol]*ptrSlot
	// dynLibs are the libraries jl_load_dynamic_library opened, by name
	// (dlload.go)
	dynLibs map[string]*Pointer
	// lbt is libblastrampoline's state (lbt.go)
	lbt lbtState
	// deferSignal is the thread's defer_signal count (jl_sigatomic_begin)
	deferSignal int
	// finalizerRNG is the GC's finalizer random state (taskswitch.go)
	finalizerRNG [5]uint64
	sessions     map[*Module]*Session
	// GeneratingOutput is jl_generating_output(): set while the VM builds
	// Base as julia builds its system image, module initializers wait
	// (modinit.go, RunModuleInitializers).
	GeneratingOutput bool
	// openModules are the modules whose definition is under way
	// (jl_current_modules), moduleInitOrder those defined whose __init__
	// waits for the outermost open one (jl_module_init_order); modinit.go
	openModules     map[*Module]int
	moduleInitOrder []*Module
	// mpfr is libmpfr's global state: the exponent range and the flags
	mpfr mpfrEnv

	// Sources holds the files include reads (load.go): julia's own sources
	// by default, rooted as julia's base/ is.
	Sources fs.FS

	// Host selects the filesystem mode (vfs.go): false, the sandbox, where
	// only julia's own tree exists and no path leaves it; true, the host,
	// where that tree stays mounted at its paths and every other path is the
	// real filesystem. Stdlib is the tree of the stdlibs mounted at Sys.STDLIB,
	// julia's own by default. Stdlib and BinDir (where the tree is mounted)
	// are read when the first file is touched; Host and WorkDir at each use.
	Host   bool
	Stdlib fs.FS
	// vfs is the filesystem the file shims share; ios the IOStreams open
	// (fsshims.go, by the memory of the ios_t Base allocates), reqs the libuv
	// requests live (by the memory of the uv_fs_t), errno the C errno.
	vfs *vfs
	ios map[*Memory]*iosState
	// iolock is how many times the (recursive) libuv lock is held
	iolock int
	reqs   map[*Memory]*uvReq
	errno  int32

	// Env is the environment julia code sees (Base's ENV): empty unless the
	// embedder fills it; the host's is never read.
	Env map[string]string
	// HomeDir is the home directory when Env holds no HOME, WorkDir the
	// current directory (pwd()): names only
	HomeDir, WorkDir string

	// BinDir is what Base takes for julia's bin directory (Sys.BINDIR,
	// jl_get_julia_bindir), a name only: nothing here reads the host's
	// filesystem through it.
	BinDir string

	// Args is the command line after julia's options, the program file
	// first, which Boot makes Core.ARGS (jl_set_ARGS, jlapi.c:53-74).
	Args []string

	// RunCompilerBootstrap runs Base_compiler.jl's Compiler.bootstrap!()
	// (Base_compiler.jl:380), which infers the compiler's own entry points
	// and then turns code generation on (Compiler/src/bootstrap.jl). There
	// is no code generation here, so unless this is set only the last step,
	// activate_codegen!(), runs: it records the inference world.
	RunCompilerBootstrap bool

	// typeinfFunc and typeinfWorld are jl_typeinf_func and
	// jl_typeinf_world (gf.c:954-961).
	typeinfFunc  any
	typeinfWorld uint64

	// gsCtr is gs_ctr (symbol.c:125), Base.gensym's counter.
	gsCtr uint32
	// idCtr numbers the objects that were given an id (objectid.go); each
	// VM has its own, so that the same program gives the same ids. moduleCtr
	// numbers the modules this VM made (newModule: module.c:510, mcounter).
	idCtr, moduleCtr uint64
	// bootIdx numbers the objects New made (image.go, enumerateBoot);
	// bootErr is why it could not.
	bootIdx  map[imgKey]int32
	bootList []reflect.Value // the same objects, by their number
	// undo logs the writes to the objects an image holds (undo.go), once a
	// Kernel turns it on
	undo    *undoLog
	bootErr error
	// typeinfTiming is the task's reentrant_timing bit 0 (gf.c:4944-4958).
	typeinfTiming bool
	// hrtick is the logical clock jl_hrtime reads while the VM generates an
	// image: Base.jl keeps two clock readings (start_base_include,
	// end_base_include) in the image, and the wall clock would make every
	// build a different file (#40 step 7: the digest is pinned).
	hrtick uint64

	// intr is set, from any goroutine, to interrupt the running cell: the
	// interpreter raises InterruptException at its next statement and for
	// as long as it stays set. intrCh wakes an event loop that waits.
	// allocs counts the elements the cell's memorynews allocated, allocMax
	// bounds them (0: unbounded); kernel is the one Kernel of this VM
	// (kernel.go).
	intr     atomic.Bool
	intrHard atomic.Bool
	intrTask *Struct // the task an interrupt is for: the cell's
	intrSent bool    // the interrupt was scheduled into that task
	ticks    uint32  // statements, counted on WebAssembly (yield_wasm.go)
	intrCh   chan struct{}
	allocs   int64
	allocMax int64
	kernel   *Kernel

	// tTask is Core.Task, task the root task (task.go)
	tTask *core.DataType
	task  *Struct

	// MaxTasks bounds the tasks that are started and have not finished, each
	// of which holds a goroutine; past it a switch to a new task stops with
	// ErrTaskLimit. Zero means DefaultMaxTasks.
	MaxTasks int
	// the tasks (taskswitch.go): cur is the task that runs and curRec its
	// record, rootRec the root task's, nextTask is ptls->next_task, exitTo
	// the task a finished task hands over to, running the records of the
	// started tasks that have not ended, wakeup whether jl_wakeup_thread was
	// called, threaded the depth of jl_enter_threaded_region, ptlsRng
	// ptls->rngseed
	cur, nextTask, exitTo *Struct
	curRec, rootRec       *taskRec
	running               map[*taskRec]struct{}
	liveTasks, taskSeq    int
	wakeup                bool
	threaded              int
	ptlsRng               uint64
	peekCond              any // the handle jl_set_peek_cond was given
	// MaxHandles bounds the libuv handles; past it a handle is refused with
	// ErrHandleLimit. Zero means DefaultMaxHandles. loop is the event loop
	// (uvloop.go), made on first use.
	MaxHandles int
	loop       *uvLoop
	// taskRecs holds each task's record, weakly: a task nothing refers to
	// goes with its record. A cleanup runs on another goroutine, so
	// taskMu guards the map.
	taskMu   sync.Mutex
	taskRecs map[weak.Pointer[Struct]]*taskRec
	// finalizersInhibited is ptls->finalizers_inhibited
	finalizersInhibited int
	// mtBackedges is jl_method_table->backedges (mtbackedge.go)
	mtBackedges map[*core.TypeName][]any

	// MaxMemoryElems bounds the elements of one memorynew; past it the
	// allocation stops with ErrMemoryLimit instead of exhausting the host.
	// emptyMemory holds each memory type's zero-length instance.
	MaxMemoryElems int
	emptyMemory    map[*core.DataType]*Memory
	// singletons are the instances of singleton types (singleton.go).
	singletons map[*core.DataType]any
	// intrinsics are the intrinsics by number (intrinsicid.go).
	intrinsics []*Intrinsic
	// reflected are the Method objects reflection made, by method and by
	// object (reflect.go).
	reflected                                             map[*dispatch.Method]*reflected
	reflectedOf                                           map[*Struct]*reflected
	tMethod, tMethodInstance, tMethodMatch, tCodeInstance *core.DataType
	tBinding, tBindingPartition                           *core.DataType
	// reservations are jl_engine_reserve's leases (codeinst.go)
	reservations []reservation
	// methodTable is Core.methodtable, julia's one method table; the VM
	// keeps methods in per-function tables (methodTableOf)
	methodTable *Struct
	// staged are the bodies the generators made, one per method and
	// signature (staged.go): not saved, a generator is pure and runs again
	stagedMu sync.Mutex
	staged   map[stagedKey]*lambda
	// irTags are the compressed IR's tag tables (ircode.go), made on first
	// use
	irTags *irTables

	// Stdout and Stderr receive what Julia code prints (Core.println,
	// print): io.Discard unless the embedder sets them. Stdin is what julia
	// reads from standard input, nil meaning an empty input. All three are
	// descriptors 0, 1 and 2 of the VM's filesystem (vfs.go). cglobals are
	// the C globals cglobal can name (vptr.go).
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	cglobals       map[expr.Symbol]*ptrSlot
	addrs          addrSpace

	// argVectors is each Expr's args vector (exprargs.go).
	argMu      sync.Mutex
	argVectors map[weak.Pointer[expr.Expr]]*Struct

	// argTuples caches argTupleType (builtins.go): the VM's own, because the
	// entries keep types of the image alive, and a table of the process kept
	// the whole image of every VM that ever ran (#130).
	argTupleMu sync.RWMutex
	argTuples  map[argKey]argTupleEntry

	// strBufs are the bytes of the Strings jl_alloc_string made, which
	// Julia code may write (strbuf.go).
	strMu   sync.Mutex
	strBufs map[uintptr]strBuf

	builtinType, intrinsicType  *core.DataType
	tError, tUndefVar           *core.DataType
	tTypeError, tMethodError    *core.DataType
	tStackOverflow, tArgError   *core.DataType
	tBounds, tUndefRef          *core.DataType
	tDivide, tLoadError         *core.DataType
	tAtomicError                *core.DataType
	tFieldError                 *core.DataType
	tExpr, tQuoteNode           *core.DataType
	tSSAValue, tSlotNumber      *core.DataType
	tArgument, tGotoNode        *core.DataType
	tGotoIfNot, tEnterNode      *core.DataType
	tReturnNode, tNewvarNode    *core.DataType
	tCodeInfo                   *core.DataType
	tLineNumberNode, tGlobalRef *core.DataType
	typeofFn                    *Function
}

// DefaultMaxDepth is the call depth a new VM allows.
const DefaultMaxDepth = 4000

// New returns a VM with Core, Base and Main, and a module named name under
// Main in which Eval runs (L, as the oracle names its scratch module).
func New() *VM {
	vm := &VM{modules: map[expr.Symbol]*Module{}, MaxDepth: DefaultMaxDepth,
		funcs: map[*core.DataType]*Function{}, ctors: map[*core.TypeName]*dispatch.Table{},
		sessions: map[*Module]*Session{}, openModules: map[*Module]int{}, others: &dispatch.Table{Name: "#callable"}, Sources: baseSources, BinDir: "/julia/bin", HomeDir: "/julia/home", WorkDir: "/julia/home",
		MaxMemoryElems: DefaultMaxMemoryElems, emptyMemory: map[*core.DataType]*Memory{}, singletons: map[*core.DataType]any{},
		reflected: map[*dispatch.Method]*reflected{}, reflectedOf: map[*Struct]*reflected{},
		argVectors: map[weak.Pointer[expr.Expr]]*Struct{}, strBufs: map[uintptr]strBuf{}, Stdout: io.Discard, Stderr: io.Discard, undo: &undoLog{max: DefaultMaxUndo},
		addrs: addrSpace{byTarget: map[any]uint64{}, byID: map[uint64]any{}}}
	vm.world.Store(1)
	vm.typeinfWorld = 1 // jl_typeinf_world's initial value (gf.c:955)
	vm.Core = vm.addModule("Core", nil)
	// Core lowers against itself, as boot.jl needs (it marks Core a top
	// module itself at its end)
	vm.Core.istopmod = true
	vm.Base = vm.addModule("Base", nil)
	vm.topModule, vm.baseModule = vm.Base, vm.Base
	vm.Main = vm.addModule("Main", nil)
	vm.Base.usings = []*Module{vm.Core}
	vm.Main.usings = []*Module{vm.Core, vm.Base}
	vm.bootCore()
	// the task starts in the newest world, after boot's definitions
	vm.taskWorld = vm.World()
	vm.enumerateBoot()
	return vm
}

func (vm *VM) addModule(name expr.Symbol, parent *Module) *Module {
	m := vm.newModule(name, parent)
	if parent == nil {
		vm.modules[name] = m // the root modules only: see modref.go
	}
	return m
}

// NewModule creates a module under Main that sees Core and Base, as a
// `module` block does.
func (vm *VM) NewModule(name expr.Symbol) *Module {
	m := vm.addModule(name, vm.Main)
	m.usings = []*Module{vm.Core, vm.Base}
	vm.Main.declare(name, 0).Value = m
	// a module made with the standard imports names Core and Base
	for _, std := range []*Module{vm.Core, vm.Base} {
		b := m.declare(std.Name, 0)
		b.Value, b.Const = std, true
	}
	return m
}

// World is the newest world.
func (vm *VM) World() uint64 { return vm.world.Load() }

// newWorld moves the counter one world ahead and returns it
// (jl_world_counter++ under the world lock).
func (vm *VM) newWorld() uint64 { return vm.world.Add(1) }

// coreExports are the names Core exports (boot.jl:207-243) that this
// version defines; ifelse, svec, Typeof and the rest stay qualified.
var coreExports = map[expr.Symbol]bool{
	"Core": true, // every module exports its own name (jl_add_default_names)
	"Any":  true, "DataType": true, "Vararg": true, "Tuple": true, "Type": true, "UnionAll": true,
	"TypeVar": true, "Union": true, "Nothing": true, "Cvoid": true, "Function": true, "Module": true,
	"Symbol": true, "Number": true, "Real": true, "Integer": true, "Bool": true, "AbstractFloat": true,
	"Float16": true, "Float32": true, "Float64": true, "Signed": true, "Int": true, "Int8": true,
	"Int16": true, "Int32": true, "Int64": true, "Unsigned": true, "UInt": true, "UInt8": true,
	"UInt16": true, "UInt32": true, "UInt64": true, "AbstractChar": true, "Char": true,
	"AbstractString": true, "String": true, "ErrorException": true, "BoundsError": true,
	"DivideError": true, "Exception": true, "StackOverflowError": true, "UndefRefError": true,
	"UndefVarError": true, "TypeError": true, "ArgumentError": true, "MethodError": true,
	"getfield": true, "nfields": true, "throw": true, "tuple": true, "===": true,
	"getglobal": true, "setglobal!": true, "isdefinedglobal": true, "<:": true, "typeof": true,
	"isa": true, "typeassert": true, "nothing": true, "Main": true,
	"Expr": true, "QuoteNode": true, "LineNumberNode": true, "GlobalRef": true,
	"fieldtype": true, "setfield!": true,
}

// setCore binds name in Core in world 0, exported when Core exports it.
func (vm *VM) setCore(name expr.Symbol, v any) {
	b := vm.Core.declare(name, 0)
	b.Value, b.Const, b.Exports = v, true, coreExports[name]
}

// bootCore binds what Core holds before boot.jl runs: the built-in types
// (builtins.c:2487-2573), the builtins and intrinsics, and the parts of
// boot.jl this first version needs, built in Go.
func (vm *VM) bootCore() {
	// Core and Main name themselves, exported (jl_add_default_names), and
	// Core names Main (jl_init_main_module, toplevel.c:49-53)
	for _, m := range []*Module{vm.Core, vm.Main} {
		self := m.declare(m.Name, 0)
		self.Value, self.Const, self.Exports = m, true, true
	}
	cm := vm.Core.declare("Main", 0)
	cm.Value, cm.Const = vm.Main, true
	for name, t := range map[expr.Symbol]any{
		"Any": core.AnyType, "Type": core.TypeType, "Nothing": core.NothingType, "nothing": nil,
		"TypeName": core.TypeNameType, "DataType": core.DataTypeType, "TypeVar": core.TypeVarType,
		"UnionAll": core.UnionAllType, "Union": core.UnionType, "TypeofBottom": core.TypeofBottomType,
		"Tuple": core.AnyTupleType, "TypeofVararg": core.TypeofVarargType, "Vararg": core.VarargType,
		"SimpleVector": core.SimpleVectorType, "Module": core.ModuleType, "Symbol": core.SymbolType,
		"Function": core.FunctionType, "Bool": core.BoolType, "Int": core.Int64Type,
		"UInt": core.UInt64Type, "Cvoid": core.NothingType,
		"Int8": core.Int8Type, "UInt8": core.UInt8Type, "Int16": core.Int16Type, "UInt16": core.UInt16Type,
		"Int32": core.Int32Type, "UInt32": core.UInt32Type, "Int64": core.Int64Type, "UInt64": core.UInt64Type,
		"Int128": core.Int128Type, "UInt128": core.UInt128Type,
		"Float16": core.Float16Type, "Float32": core.Float32Type, "Float64": core.Float64Type,
		"Number": core.NumberType, "Real": core.RealType, "AbstractFloat": core.AbstractFloatType,
		"Integer": core.IntegerType, "Signed": core.SignedType, "Unsigned": core.UnsignedType,
		"AbstractString": core.AbstractStringType, "String": core.StringType, "Char": core.CharType,
		"AbstractChar": core.AbstractCharType, "Exception": core.ExceptionType,
		// builtins.c:2530-2538
		"AddrSpace": core.AddrSpaceType, "CPU": core.CPU, "Ref": core.RefType, "Ptr": core.PtrType,
		"AbstractArray": core.AbstractArrayType, "DenseArray": core.DenseArrayType, "Array": core.ArrayType,
		"GenericMemory": core.GenericMemoryType, "GenericMemoryRef": core.GenericMemoryRefType,
		"Core": vm.Core, "Base": vm.Base, "Main": vm.Main,
	} {
		vm.setCore(name, t)
	}
	vm.builtinType = mustType("Core", "Builtin", core.FunctionType, true, nil, nil)
	vm.setCore("Builtin", vm.builtinType)
	// primitive type IntrinsicFunction <: Builtin 32 end (jltypes.c): one
	// value per intrinsic, its number
	vm.intrinsicType = core.NewIncompletePrimitive("Core", "IntrinsicFunction", nil, 32)
	must(0, vm.intrinsicType.SetSuper(vm.builtinType))
	vm.setCore("IntrinsicFunction", vm.intrinsicType)

	// boot.jl:368-446, the exceptions the interpreter itself raises
	ex := func(name expr.Symbol, fields []expr.Symbol, types ...any) *core.DataType {
		t := mustType("Core", string(name), core.ExceptionType, false, fields, types)
		vm.setCore(name, t)
		return t
	}
	vm.tError = ex("ErrorException", []expr.Symbol{"msg"}, core.AbstractStringType)
	vm.tBounds = ex("BoundsError", []expr.Symbol{"a", "i"}, core.AnyType, core.AnyType)
	vm.tDivide = ex("DivideError", nil)
	vm.tStackOverflow = ex("StackOverflowError", nil)
	vm.tUndefRef = ex("UndefRefError", nil)
	vm.tUndefVar = ex("UndefVarError", []expr.Symbol{"var", "world", "scope"}, core.SymbolType, core.UInt64Type, core.AnyType)
	vm.tTypeError = ex("TypeError", []expr.Symbol{"func", "context", "expected", "got"},
		core.SymbolType, core.AnyType, core.TypeType, core.AnyType)
	vm.tArgError = ex("ArgumentError", []expr.Symbol{"msg"}, core.AbstractStringType)
	vm.tMethodError = ex("MethodError", []expr.Symbol{"f", "args", "world"}, core.AnyType, core.AnyType, core.UInt64Type)

	// the AST types (jltypes.c:3284-3288, 3387-3399, 3455-3459), the types of
	// quoted code a program holds as a value
	vecAny, _ := core.Apply(core.ArrayType, core.AnyType, int64(1))
	vm.tExpr, _ = core.NewType("Core", "Expr", core.AnyType, false, true,
		[]expr.Symbol{"head", "args"}, []any{core.SymbolType, vecAny})
	vm.tQuoteNode = mustType("Core", "QuoteNode", core.AnyType, false, []expr.Symbol{"value"}, []any{core.AnyType})
	vm.tLineNumberNode = mustType("Core", "LineNumberNode", core.AnyType, false,
		[]expr.Symbol{"line", "file"}, []any{core.Int64Type, core.TypeUnion(core.SymbolType, core.NothingType)})
	// julia clears mayinlinealloc of GlobalRef by hand: "not at all
	// worthwhile, since the only constructor returns a boxed object"
	// (jltypes.c:3289)
	vm.tGlobalRef = mustType("Core", "GlobalRef", core.AnyType, false,
		[]expr.Symbol{"mod", "name", "binding"}, []any{core.ModuleType, core.SymbolType, core.AnyType})
	vm.tGlobalRef.Name.MayInlineAlloc = false
	for name, t := range map[expr.Symbol]*core.DataType{"Expr": vm.tExpr, "QuoteNode": vm.tQuoteNode,
		"LineNumberNode": vm.tLineNumberNode, "GlobalRef": vm.tGlobalRef} {
		vm.setCore(name, t)
	}

	vm.bootCTypes()
	vm.bootBuiltins()
	vm.bootTypedefs()
	vm.bootIntrinsics()
	vm.bootMemory()
	vm.bootBuiltins2()
	vm.bootPointers()
	vm.bootShims()

	// Base.iterate, the iterate lowering passes to Core._apply_iterate for
	// every splat: declared with no methods, so that spreading a tuple
	// (which never calls it) works; calling it is a MethodError until
	// Base's methods run
	must(vm.declareFunction(vm.Base, "iterate"))
	vm.Base.own("iterate").Exports = true

	// boot.jl:282-286: Typeof(x) = isa(x,Type) ? Type{x} : typeof(x), a
	// generic function of Core with one method; built here until boot.jl
	// itself is evaluated.
	vm.typeofFn = vm.newFunction(vm.Core, "Typeof")
	vm.setCore("Typeof", vm.typeofFn)
	sig, _ := core.Apply(core.AnyTupleType, core.AnyType)
	m, _ := vm.typeofFn.Table.Define(sig, vm.newWorld(), nil)
	m.Def = goMethod(func(vm *VM, args []any) (any, error) {
		x := args[0]
		if core.IsType(x) {
			return core.Apply(core.TypeType, x)
		}
		return vm.typeOf(x), nil
	})
}

// goMethod is the body of a method written in Go.
type goMethod func(vm *VM, args []any) (any, error)

func mustType(module, name string, super *core.DataType, abstract bool, fields []expr.Symbol, types []any) *core.DataType {
	t, err := core.NewType(module, name, super, abstract, false, fields, types)
	if err != nil {
		panic(err)
	}
	return t
}

// newFunction creates a generic function: a singleton type `typeof(f)`
// named #f under Function (jl_declare_const_gf, jl_new_generic_function).
func (vm *VM) newFunction(m *Module, name expr.Symbol) *Function {
	t := mustType(string(m.Name), "#"+string(name), core.FunctionType, false, nil, nil)
	t.Name.ModuleRef = m
	fn := &Function{Name: name, Type: t, Table: &dispatch.Table{Name: string(name), Head: t}}
	vm.funcs[t] = fn
	return fn
}

// typeOf is jl_typeof.
func (vm *VM) typeOf(v any) any {
	switch x := v.(type) {
	case nil:
		return core.NothingType
	case int8:
		return core.Int8Type
	case int16:
		return core.Int16Type
	case int32:
		return core.Int32Type
	case uint8:
		return core.UInt8Type
	case uint16:
		return core.UInt16Type
	case uint32:
		return core.UInt32Type
	case uint64:
		return core.UInt64Type
	case Int128:
		return core.Int128Type
	case UInt128:
		return core.UInt128Type
	case float32:
		return core.Float32Type
	case float64:
		return core.Float64Type
	case Float16:
		return core.Float16Type
	case BFloat16:
		return core.BFloat16Type
	case string:
		return core.StringType
	case expr.Char:
		return core.CharType
	case *Tuple:
		return x.Type
	case *Struct:
		return x.Type
	case *Function:
		return x.Type
	case *Builtin:
		return x.Type
	case SVec:
		return core.SimpleVectorType
	case *Memory:
		return x.Type
	case *MemoryRef:
		return x.Type
	case *Pointer:
		return x.Type
	case PrimValue:
		return x.Type
	case *Intrinsic:
		return vm.intrinsicType
	case *Module:
		return core.ModuleType
	case *expr.Expr:
		return vm.tExpr
	case expr.QuoteNode:
		return vm.tQuoteNode
	case expr.LineNumberNode:
		return vm.tLineNumberNode
	case expr.GlobalRef:
		return vm.tGlobalRef
	case expr.SSAValue:
		return vm.tSSAValue
	case expr.SlotNumber:
		return vm.tSlotNumber
	case expr.Argument:
		return vm.tArgument
	case expr.GotoNode:
		return vm.tGotoNode
	case expr.GotoIfNot:
		return vm.tGotoIfNot
	case expr.EnterNode:
		return vm.tEnterNode
	case expr.ReturnNode, expr.Unreachable:
		return vm.tReturnNode
	case expr.NewvarNode:
		return vm.tNewvarNode
	case *expr.CodeInfo:
		return vm.tCodeInfo
	case *Binding:
		return vm.tBinding
	}
	if t := core.TypeOf(v); t != nil {
		return t
	}
	panic(fmt.Sprintf("interp: no Julia type for the Go value %T", v))
}
