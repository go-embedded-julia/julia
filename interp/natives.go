package interp

import (
	"crypto/sha256"
	"encoding/hex"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"
	"weak"

	"github.com/go-embedded-julia/julia/core"
	"github.com/go-embedded-julia/julia/internal/utf8proc"
)

// Native stand-ins for two Base methods whose julia body is what julia itself
// does not run (#71).
//
//   - _deleteend!(a::Vector, delta) (array.jl:1226-1236) shrinks a vector by
//     calling `@inbounds _unsetindex!(a, i)` for each element it drops.
//     _unsetindex!(::MemoryRef{T}) (genericmemory.jl:78-101) returns at once
//     when the element type is isbits and pointer-free
//     (`arrayelem == isbits && datatype_pointerfree(T) && return A`, line 88),
//     so julia's compiler, which inlines it, removes the loop: shrinking a
//     Vector{UInt8} costs a store of the new size. Interpreted, each dropped
//     element cost about 200 julia calls (the bounds check, memoryref, reinterpret
//     behind them): `normalize` of a string spent 600 calls per character in the
//     `resize!` that shrinks its buffer.
//   - reinterpret(::Type{Out}, x) (essentials.jl:730-737) is
//     `bitcast(Out, x)` when Out and typeof(x) are primitive types; julia emits
//     an LLVM bitcast for it (the bitcast intrinsic, runtime_intrinsics.c
//     jl_bitcast, codegen emit_bitcast). Every shift, `unsigned` and `signed` of
//     Base calls it; interpreted, its body (isprimitivetype of each,
//     unwrap_unionall, `==`) is about ten julia calls.
//
// A native stands for ONE method of the image, found by its definition (file,
// line, number of arguments) and by a hash of its lowered body, so that an image
// built from another julia gets none of them. It answers the cases it covers and
// says it has not handled anything else (handled false), in which case the julia
// body runs as before: an error to throw, an element type that needs clearing, an
// argument of another type. The args a native is given are BORROWED from the
// caller's frame (callFunction): it may read them and must not keep the slice.
type nativeFn func(vm *VM, args []any) (res any, handled bool, err error)

type nativeSpec struct {
	file  string
	line  int32
	nargs int    // with the function itself
	body  string // hash of the lowered body, hex, see bodyHash
	fn    nativeFn
}

var natives = []nativeSpec{
	// array.jl:1226, _deleteend!(a::Vector, delta::Integer)
	{"array.jl", 1226, 3, "a9f1629e8f277fcc13421605c749b0120750aff40b92acd87c7909f15f6c984c", nativeDeleteEnd},
	// essentials.jl:730, reinterpret(::Type{Out}, x) where {Out}
	{"essentials.jl", 730, 3, "a1fbc11c0bf724582fff987ac554d94d596d061e8c2e311ccdcbb283f78987ea", nativeReinterpret},
	// strings/unicode.jl:640 and :656, uppercase and lowercase of an AbstractString
	{"strings/unicode.jl", 640, 2, "7e769ec8fd83c9f793a73f617de43596264ec781119240d4581a8831a885189e", nativeCaseMap(utf8proc.ToUpper)},
	{"strings/unicode.jl", 656, 2, "23e02162ddd4280996a49e77a7a628ff91e0f144e92d1c98e100cea35a177a04", nativeCaseMap(utf8proc.ToLower)},
}

// nativeCaseMap is uppercase(s::AbstractString) and lowercase(s) of
// strings/unicode.jl:640 and :656 for a String or a SubString{String}: their
// body is `map(f, s)` (strings/basic.jl:665), a julia loop that costs about 600
// calls per character here and that julia compiles. For each character c of a
// valid UTF-8 string, f(c) is `'a' <= c <= 'z' ? c - 0x20 : c` within ASCII and
// utf8proc_toupper(c) outside it (lowercase alike), which internal/utf8proc's
// table answers for both: m. A string that is not valid UTF-8, whose bytes
// julia iterates as malformed characters, is the body's.
func nativeCaseMap(m func(int32) int32) nativeFn {
	return func(vm *VM, args []any) (any, bool, error) {
		if len(args) != 1 {
			return nil, false, nil
		}
		s, ok := utf8Source(args[0])
		if !ok || !utf8.ValidString(s) {
			return nil, false, nil
		}
		var b strings.Builder
		b.Grow(len(s) + len(s)/8)
		for i := 0; i < len(s); {
			if c := s[i]; c < utf8.RuneSelf {
				b.WriteByte(byte(m(int32(c))))
				i++
				continue
			}
			r, size := utf8.DecodeRuneInString(s[i:])
			b.WriteRune(rune(m(int32(r))))
			i += size
		}
		return b.String(), true, nil
	}
}

// utf8Source is the bytes of a String or of a SubString{String} (its string, its
// offset and its number of code units).
func utf8Source(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case *Struct:
		if x.Type.Name.Name != "SubString" || x.Type.Name.Module != "Base" || len(x.Fields) != 3 {
			return "", false
		}
		s, ok1 := x.Fields[0].(string)
		off, ok2 := x.Fields[1].(int64)
		n, ok3 := x.Fields[2].(int64)
		if !ok1 || !ok2 || !ok3 || off < 0 || n < 0 || off > int64(len(s)) || n > int64(len(s))-off {
			return "", false
		}
		return s[off : off+n], true
	}
	return "", false
}

// bodyHash is the hash of a lambda's lowered statements.
func bodyHash(l *lambda) string {
	h := sha256.New()
	if l.c != nil && l.c.src != nil {
		for _, st := range l.c.src.Code {
			h.Write([]byte(showValue(st)))
			h.Write([]byte{0})
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// nativeCache is what nativeOf found for each lambda asked about: a nativeFn,
// or nil for a lambda no native stands for. The key is a weak pointer, removed
// when the lambda is collected, so that the cache keeps no kernel alive; and it
// is not a field of lambda, because the shape of the types an image holds is
// part of its key.
var nativeCache sync.Map // weak.Pointer[lambda] -> nativeFn (nil for none)

// nativesDisabled turns every native off, so that a test can run the julia
// bodies against them.
var nativesDisabled atomic.Bool

// nativeOf is the native that stands for l, or nil.
func nativeOf(l *lambda) nativeFn {
	if nativesDisabled.Load() {
		return nil
	}
	// Every call of the interpreter asks: the lambdas at a line no native has
	// (nearly all of them) are answered by a comparison, before any map and any
	// weak pointer. (Measured: weak.Make and a sync.Map lookup per call took
	// 40 % of a plain loop.)
	candidate := false
	for i := range natives {
		if natives[i].line == l.line {
			candidate = true
			break
		}
	}
	if !candidate {
		return nil
	}
	key := weak.Make(l)
	if v, ok := nativeCache.Load(key); ok {
		fn, _ := v.(nativeFn)
		return fn
	}
	var found nativeFn
	for _, s := range natives {
		if s.line != l.line || s.nargs != l.nargs || !strings.HasSuffix(string(l.file), s.file) {
			continue
		}
		if bodyHash(l) == s.body {
			found = s.fn
			break
		}
	}
	nativeCache.Store(key, found)
	runtime.AddCleanup(l, forgetNative, key)
	return found
}

// forgetNative drops the cache entry of a lambda that has been collected.
func forgetNative(k weak.Pointer[lambda]) { nativeCache.Delete(k) }

// nativeReinterpret is reinterpret(::Type{Out}, x) for a primitive Out and a
// primitive x: bitcast(Out, x). Anything else, or a bitcast that refuses (a size
// that does not match), is the body's.
func nativeReinterpret(vm *VM, args []any) (any, bool, error) {
	if len(args) != 2 || !isPrimitive(args[1]) {
		return nil, false, nil
	}
	if _, ok := args[0].(*core.DataType); !ok {
		return nil, false, nil
	}
	v, err := biBitcast(vm, args)
	if err != nil {
		return nil, false, nil
	}
	return v, true, nil
}

// nativeDeleteEnd is _deleteend!(a::Vector, delta::Integer) for an element
// type that holds no pointer: the size drops by delta and nothing is cleared.
func nativeDeleteEnd(vm *VM, args []any) (any, bool, error) {
	if len(args) != 2 {
		return nil, false, nil
	}
	a, ok := args[0].(*Struct)
	if !ok || len(a.Fields) < 2 || a.Type.Name.Name != "Array" || a.Type.Name.Module != "Core" {
		return nil, false, nil
	}
	delta, ok := args[1].(int64)
	size, ok2 := a.Fields[1].(*Tuple)
	elem, ok3 := a.Type.Parameters[0].(*core.DataType)
	if !ok || !ok2 || !ok3 || len(size.Elems) != 1 || !elem.IsBits() {
		return nil, false, nil
	}
	n, ok := size.Elems[0].(int64)
	if !ok || delta < 0 || delta > n {
		return nil, false, nil // the julia body throws
	}
	a.Fields[1] = vm.newTuple([]any{n - delta})
	return nil, true, nil
}
