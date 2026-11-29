package interp

import (
	"bufio"
	"compress/gzip"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-embedded-julia/julia/core"
	"github.com/go-embedded-julia/julia/internal/utf8proc"
)

// substring is a SubString{String} as the interpreter holds one.
func substring(s string, off, n int64) *Struct {
	return &Struct{
		Type:   &core.DataType{Name: &core.TypeName{Name: "SubString", Module: "Base"}},
		Fields: []any{s, off, n},
	}
}

func runesHex(s string) string {
	var h []string
	for _, r := range s {
		h = append(h, strconv.FormatInt(int64(r), 16))
	}
	return strings.Join(h, " ")
}

func hexString(f string) string {
	var b strings.Builder
	for _, h := range strings.Fields(f) {
		n, _ := strconv.ParseUint(h, 16, 32)
		b.WriteRune(rune(n))
	}
	return b.String()
}

// The native of uppercase and lowercase answers what julia 1.12.6 answered
// (internal/utf8proc/testdata/strings.golden.gz, written by oracle.jl: the
// curated and 2500 random strings, their uppercase and their lowercase), for a
// String and for a SubString{String} of it.
func TestNativeCaseMapAgainstJulia(t *testing.T) {
	up, low := nativeCaseMap(utf8proc.ToUpper), nativeCaseMap(utf8proc.ToLower)
	f, err := os.Open("../internal/utf8proc/testdata/strings.golden.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(z)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	n := 0
	for sc.Scan() {
		fields := strings.Split(sc.Text(), " | ")
		s := hexString(fields[0])
		for i, c := range []struct {
			fn   nativeFn
			want string
		}{{up, fields[7]}, {low, fields[8]}} {
			wrapped := "é" + s + "É"
			for _, arg := range []any{s, substring(wrapped, int64(len("é")), int64(len(s)))} {
				v, handled, err := c.fn(nil, []any{arg})
				if !handled || err != nil {
					t.Fatalf("string %q: handled %v, %v", fields[0], handled, err)
				}
				if got := runesHex(v.(string)); got != c.want {
					t.Fatalf("string %s, map %d, %T\n  ours:  %s\n  julia: %s", fields[0], i, arg, got, c.want)
				}
			}
		}
		n++
	}
	if sc.Err() != nil || n < 2000 {
		t.Fatalf("%d strings compared, %v", n, sc.Err())
	}
}

// Every code point, and every ASCII byte: what julia does for a character
// (`c - 0x20` within a-z, utf8proc_toupper outside) is the table's.
func TestNativeCaseMapEveryCodePoint(t *testing.T) {
	for name, c := range map[string]struct {
		fn    nativeFn
		m     func(int32) int32
		ascii func(byte) byte
	}{
		"upper": {nativeCaseMap(utf8proc.ToUpper), utf8proc.ToUpper, func(b byte) byte {
			if 'a' <= b && b <= 'z' {
				return b - 0x20
			}
			return b
		}},
		"lower": {nativeCaseMap(utf8proc.ToLower), utf8proc.ToLower, func(b byte) byte {
			if 'A' <= b && b <= 'Z' {
				return b + 0x20
			}
			return b
		}},
	} {
		for b := 0; b < 0x80; b++ {
			v, handled, _ := c.fn(nil, []any{string(rune(b))})
			if !handled || v.(string) != string([]byte{c.ascii(byte(b))}) {
				t.Errorf("%s of byte %#x: %q", name, b, v)
			}
		}
		var all strings.Builder
		var want strings.Builder
		for r := rune(0x80); r <= utf8.MaxRune; r++ {
			if !utf8.ValidRune(r) {
				continue
			}
			all.WriteRune(r)
			want.WriteRune(rune(c.m(int32(r))))
		}
		v, handled, _ := c.fn(nil, []any{all.String()})
		if !handled || v.(string) != want.String() {
			t.Errorf("%s of every code point differs from the table", name)
		}
	}
}

// What the native does not answer is the body's: another type, another
// number of arguments, a string julia iterates as malformed characters, a
// SubString that does not hold what its fields say.
func TestNativeCaseMapDeclines(t *testing.T) {
	fn := nativeCaseMap(utf8proc.ToUpper)
	good := substring("héllo", 0, 3)
	other := func(s *Struct, f func(*Struct)) *Struct {
		c := &Struct{Type: s.Type, Fields: append([]any(nil), s.Fields...)}
		f(c)
		return c
	}
	for name, args := range map[string][]any{
		"no argument":                {},
		"two arguments":              {"a", "b"},
		"an Int":                     {int64(1)},
		"a Char":                     {uint32(65)},
		"a lone continuation":        {"a\x80b"},
		"a truncated sequence":       {"é\xc3"},
		"a surrogate":                {"\xed\xa0\x80"},
		"an overlong NUL":            {"\xc0\x80"},
		"past U+10FFFF":              {"\xf4\x90\x80\x80"},
		"a 0xff byte":                {"\xff"},
		"a cut sequence":             {substring("héllo", 0, 2)}, // ends inside é
		"another struct":             {other(good, func(s *Struct) { s.Type = &core.DataType{Name: &core.TypeName{Name: "Foo", Module: "Base"}} })},
		"another module":             {other(good, func(s *Struct) { s.Type = &core.DataType{Name: &core.TypeName{Name: "SubString", Module: "Main"}} })},
		"too few fields":             {other(good, func(s *Struct) { s.Fields = s.Fields[:2] })},
		"a string that is no String": {other(good, func(s *Struct) { s.Fields[0] = int64(1) })},
		"an offset that is no Int":   {other(good, func(s *Struct) { s.Fields[1] = int32(0) })},
		"a count that is no Int":     {other(good, func(s *Struct) { s.Fields[2] = int32(1) })},
		"a negative offset":          {other(good, func(s *Struct) { s.Fields[1] = int64(-1) })},
		"a negative count":           {other(good, func(s *Struct) { s.Fields[2] = int64(-1) })},
		"an offset past the end":     {other(good, func(s *Struct) { s.Fields[1] = int64(7) })},
		"a count past the end":       {other(good, func(s *Struct) { s.Fields[2] = int64(7) })},
		"an overflowing count":       {other(good, func(s *Struct) { s.Fields[1], s.Fields[2] = int64(1), int64(1<<63-1) })},
	} {
		v, handled, err, crashed := func() (v any, handled bool, err error, crashed any) {
			defer func() { crashed = recover() }() // a guard that is gone is a test that fails, not a crash
			v, handled, err = fn(nil, args)
			return
		}()
		if crashed != nil || v != nil || handled || err != nil {
			t.Errorf("%s: %v %v %v, crashed with %v", name, v, handled, err, crashed)
		}
	}
	// the edge that is answered: the last bytes of the string, and none
	for _, c := range []struct {
		arg  any
		want string
	}{{substring("héllo", 3, 3), "LLO"}, {substring("héllo", 5, 0), ""}, {substring("héllo", 0, 3), "HÉ"}, {"", ""}} {
		if v, handled, err := fn(nil, []any{c.arg}); !handled || err != nil || v != c.want {
			t.Errorf("%v: %v %v %v, want %q", c.arg, v, handled, err, c.want)
		}
	}
}

// FuzzNativeCaseMap: whatever the bytes, the native answers exactly when they
// are valid UTF-8, with the mapping of each character; and a SubString of it
// is the same as the String of its bytes.
func FuzzNativeCaseMap(f *testing.F) {
	for _, s := range []string{"", "abc", "ABC", "héllo wörld", "ß ǆ ΑΣ ﬁ", "\xff", "a\x80", "\xed\xa0\x80", "\U0010ffff", "İ ı ẞ"} {
		f.Add([]byte(s), uint8(1), uint8(2))
	}
	up, low := nativeCaseMap(utf8proc.ToUpper), nativeCaseMap(utf8proc.ToLower)
	f.Fuzz(func(t *testing.T, b []byte, a, z uint8) {
		s := string(b)
		for _, c := range []struct {
			fn nativeFn
			m  func(int32) int32
		}{{up, utf8proc.ToUpper}, {low, utf8proc.ToLower}} {
			v, handled, err := c.fn(nil, []any{s})
			if err != nil || handled != utf8.ValidString(s) {
				t.Fatalf("%q: handled %v, %v", s, handled, err)
			}
			if handled {
				var want strings.Builder
				for _, r := range s {
					want.WriteRune(rune(c.m(int32(r))))
				}
				if v != want.String() {
					t.Fatalf("%q: %q, want %q", s, v, want.String())
				}
			}
			lo, hi := int(a)%(len(s)+1), int(z)%(len(s)+1)
			if lo > hi {
				lo, hi = hi, lo
			}
			sv, sh, serr := c.fn(nil, []any{substring(s, int64(lo), int64(hi-lo))})
			pv, ph, _ := c.fn(nil, []any{s[lo:hi]})
			if sh != ph || sv != pv || serr != nil {
				t.Fatalf("%q[%d:%d]: %v %v, the String %v %v", s, lo, hi, sv, sh, pv, ph)
			}
		}
	})
}

// The natives of uppercase and lowercase against the julia bodies they stand
// for, on the Base image (JLGO_BASE=1; JLGO_KERNEL_IMAGE names an image): the
// curated strings, malformed ones (a lone continuation byte, a truncated
// sequence, a surrogate, an overlong form, 0xff), SubStrings, and the types
// the native does not take.
func TestNativeCaseMapAgainstTheJuliaBody(t *testing.T) {
	k := baseKernelForBench(t)
	ctx := context.Background()
	cases := []string{
		`""`, `"abc XYZ 019 _-"`, `"Héllo wörld ǆ ß Straße ﬁ é 각 ΑΣ İ ı ẞ"`, `"\U10ffff￿Ꙋ"`,
		`String(UInt8[0x61, 0x80, 0x62])`, `String(UInt8[0xc3])`, `String(UInt8[0xe2, 0x82])`, `String(UInt8[0xed, 0xa0, 0x80, 0x61])`,
		`String(UInt8[0xc0, 0x80, 0x41])`, `String(UInt8[0xff, 0x41, 0xc3, 0xa9])`, `String(UInt8[0xf4, 0x90, 0x80, 0x80])`,
		`SubString("héllo wörld", 2, 8)`, `SubString("héllo", 1, 0)`, `SubString("aé\xffb", 1, 4)`, `SubString(SubString("héllo wörld", 2), 3)`,
		`"héllo"[2:end]`, `view("ÀÉÎ", 1:2)`, `Base.Unicode.uppercasefirst("élan")`, `titlecase("hello wörld")`,
		`codeunits("abc")`, `GenericString("héllo")`,
	}
	for _, c := range cases {
		for _, f := range []string{"uppercase", "lowercase"} {
			src := fmt.Sprintf(`let s = %s; r = %s(s); (typeof(r), codeunits(r)); end`, c, f)
			nativesDisabled.Store(true)
			want := evalValue(k, ctx, src)
			nativesDisabled.Store(false)
			if got := evalValue(k, ctx, src); got != want {
				t.Errorf("%s\n  natives: %s\n  julia:   %s", src, got, want)
			}
		}
	}
	nativesDisabled.Store(false)
	// the native is the one found for the image's methods (file, line, hash): the
	// julia body runs this in half a minute and more, the native in a millisecond
	for _, f := range []string{"uppercase", "lowercase"} {
		r := k.Eval(ctx, f+`(repeat("Héllo wörld ", 8000)); nothing`)
		if r.Err != nil || r.Elapsed > 3*time.Second {
			t.Errorf("%s of 96 000 characters: %v in %v, the native is not the one in use", f, r.Err, r.Elapsed)
		}
	}
}

// The registry holds the two case maps at the lines of julia 1.12.6's
// strings/unicode.jl, and each answers for its function.
func TestNativeCaseMapsAreRegistered(t *testing.T) {
	for line, c := range map[int32]struct{ in, want string }{640: {"aé ß", "AÉ ẞ"}, 656: {"AÉ ẞ", "aé ß"}} {
		n := 0
		for _, s := range natives {
			if s.line != line || s.file != "strings/unicode.jl" {
				continue
			}
			n++
			if v, handled, err := s.fn(nil, []any{c.in}); s.nargs != 2 || len(s.body) != 64 || !handled || err != nil || v != c.want {
				t.Errorf("line %d: nargs %d, hash %q, %v %v %v, want %q", line, s.nargs, s.body, v, handled, err, c.want)
			}
		}
		if n != 1 {
			t.Errorf("unicode.jl:%d: %d natives", line, n)
		}
	}
}

func evalValue(k *Kernel, ctx context.Context, src string) string {
	r := k.Eval(ctx, src)
	if r.Err != nil {
		return "!" + r.Err.Error()
	}
	return r.Value
}
