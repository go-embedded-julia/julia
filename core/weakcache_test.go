package core

import (
	"runtime"
	"strings"
	"testing"
	"weak"
)

// internDropped interns a type of tn that nothing else holds, and says where
// it was cached; the type itself does not outlive the call.
//
//go:noinline
func internDropped(mk func(p any) *DataType, p any) weak.Pointer[DataType] {
	d := Intern(mk(p))
	return weak.Make(d)
}

// collected runs collections until w is nil, as the cleanups and weak pointers
// of the runtime need more than one cycle to settle.
func collected[T any](w weak.Pointer[T]) bool {
	for i := 0; i < 20; i++ {
		runtime.GC()
		if w.Value() == nil {
			return true
		}
	}
	return false
}

// A cached type nothing else holds is collected, and the cache of its name
// neither lists it nor finds it (#130: a process-wide cache that held the
// types of a dropped VM kept the whole image they lead to).
func TestCachedTypeIsWeak(t *testing.T) {
	tn, mk := internHost("WeakHost")
	keep := Intern(mk(Int8Type))
	w := internDropped(mk, Int64Type)
	u := internDropped(mk, TypeUnion(Int8Type, Int16Type)) // not hashed: the linear list
	if !collected(w) || !collected(u) {
		t.Fatal("a cached type nothing holds was not collected")
	}
	if got := tn.CachedTypes(); len(got) != 1 || got[0] != keep {
		t.Errorf("CachedTypes lists %v, want only the live type", got)
	}
	// the same key makes a new type, which the cache then holds
	again := Intern(mk(Int64Type))
	if Intern(mk(Int64Type)) != again {
		t.Error("an equal type is not the cached one after a collection")
	}
	if Intern(mk(Int8Type)) != keep {
		t.Error("the live type is not found")
	}
	runtime.KeepAlive(keep)
}

// appendLive drops the entries of collected types into a new list, and the
// list that does not hash only when its length is a power of two from 8.
func TestAppendLive(t *testing.T) {
	_, mk := internHost("AppendLiveHost")
	dead := func() cacheEntry { // a weak entry whose type is gone
		e := cacheEntry{w: weak.Make(mk(Int32Type))}
		if !collected(e.w) {
			t.Fatal("test type not collected")
		}
		return e
	}
	lt := Intern(mk(Int8Type))
	defer runtime.KeepAlive(lt)
	live := newCacheEntry(lt)
	if live.get() == nil {
		t.Fatal("a live entry reads as collected")
	}
	if (cacheEntry{keep: live.get()}).get() != live.get() {
		t.Error("an entry that keeps its type does not return it")
	}

	hashed := []cacheEntry{dead(), live, dead()}
	got := appendLive(hashed, live, false)
	if len(got) != 2 || len(hashed) != 3 {
		t.Errorf("hashed list: %d entries (old %d), want 2 (old 3 unchanged)", len(got), len(hashed))
	}

	var long []cacheEntry
	for i := 0; i < 7; i++ {
		long = append(long, dead())
	}
	if got := appendLive(long, live, true); len(got) != 8 {
		t.Errorf("a list of 7 was compacted: %d entries", len(got))
	}
	long = append(long, dead())
	if got := appendLive(long, live, true); len(got) != 1 {
		t.Errorf("a list of 8 dead entries kept %d entries, want just the new one", len(got))
	}
	if got := appendLive(nil, live, true); len(got) != 1 {
		t.Errorf("an empty list grew to %d", len(got))
	}
	runtime.KeepAlive(live)
}

// cacheOrGet searches once before it inserts, so a bound of no retry at all
// refuses a new type: the loop that cannot end is a panic, not a hang.
func TestCacheOrGetRetryBound(t *testing.T) {
	_, mk := internHost("RetryBound")
	old := maxCacheRetries
	maxCacheRetries = 0
	defer func() { maxCacheRetries = old }()
	defer func() {
		r, _ := recover().(string)
		if !strings.HasSuffix(r, ": 0 retries") {
			t.Errorf("a search that never settles: %q, want a panic naming 0 retries", r)
		}
	}()
	Intern(mk(Int64Type))
}

// A bound of one retry is enough for a type that is new: the search that finds
// nothing inserts at the second pass, not at the first and not never (a guard
// that never inserts would end in the panic of the bound, which is asserted
// here as a failure, not left to crash the suite).
func TestCacheOrGetInsertsAtTheSecondPass(t *testing.T) {
	tn, mk := internHost("SecondPass")
	old := maxCacheRetries
	maxCacheRetries = 1
	defer func() { maxCacheRetries = old }()
	var got *DataType
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("a new type was not inserted within one retry: %v", r)
			}
		}()
		got = Intern(mk(Int64Type))
	}()
	if c := tn.CachedTypes(); len(c) != 1 || c[0] != got {
		t.Errorf("the new type is not the one cached: %v", c)
	}
	runtime.KeepAlive(got)
}

// The Type{Wrapper} a name caches is a shortcut: when the name does not hold
// it (its entry is empty, as a static name's is until the hint is set), the
// search goes on in the cache of Type and finds the type that is there.
func TestLookupTypeFallsBackWhenTheWrapperIsNotCached(t *testing.T) {
	k, err := NewType("Main", "NoShortcut", AnyType, false, false, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ty := mustApply(TypeType, k.Name.Wrapper).(*DataType)
	if got := k.Name.TypeofWrapper(); got != ty {
		t.Fatalf("interning Type{W} did not cache it: %v", got)
	}
	k.Name.typeofWrapper = cacheEntry{}
	if got := lookupType(TypeTypeName, []any{k.Name.Wrapper}); got != ty {
		t.Errorf("lookupType without the shortcut found %v, want the interned type", got)
	}
	// and when the name does hold one (set by a hint, not interned), it is the
	// answer, before the cache is searched
	hinted := &DataType{Name: TypeTypeName}
	k.Name.typeofWrapper = newCacheEntry(hinted)
	if got := lookupType(TypeTypeName, []any{k.Name.Wrapper}); got != hinted {
		t.Errorf("lookupType ignored the cached Type{Wrapper}: %v", got)
	}
	runtime.KeepAlive(hinted)
	runtime.KeepAlive(ty)
	runtime.KeepAlive(k)
}

// A Commit that finds the generation of a name changed refuses, even when the
// bucket holds as many types as before: a collected one went and another came.
func TestInternerCommitRefusesSameLengthChange(t *testing.T) {
	tn, mk := internHost("InternerGen")
	if !collected(internDropped(mk, Int64Type)) {
		t.Fatal("the first type was not collected")
	}
	in := NewInterner()
	a := mk(Int64Type)
	if c, shared := in.Resolve(a); c != a || shared {
		t.Fatal("a type whose only equal was collected is not new")
	}
	// another goroutine interns an equal type: the bucket compacts, and holds
	// one entry again, as it did when the Interner read it
	b := Intern(mk(Int64Type))
	if err := in.Commit(); !IsInternChanged(err) {
		t.Fatalf("Commit: %v", err)
	}
	if got := tn.CachedTypes(); len(got) != 1 || got[0] != b {
		t.Errorf("a refused Commit changed the cache: %v", got)
	}
	runtime.KeepAlive(b)
}
