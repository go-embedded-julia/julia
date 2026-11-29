package interp

import (
	"bytes"
	"context"
	"os"
	"runtime"
	"runtime/pprof"
	"testing"
	"time"
)

// settledHeap is HeapInuse after the collector has run until the heap stops
// shrinking: a finalizer or a cleanup frees what it frees one cycle after the
// object it is attached to.
func settledHeap() uint64 {
	var ms runtime.MemStats
	prev := ^uint64(0)
	for i := 0; i < 8; i++ {
		runtime.GC()
		runtime.ReadMemStats(&ms)
		if ms.HeapInuse >= prev {
			break
		}
		prev = ms.HeapInuse
	}
	return ms.HeapInuse
}

// A Base kernel that is closed leaves nothing behind (#130): each Base test
// kept 1.5 to 2 GB after it returned, so that several in one process reached
// 7 to 12 GB. The Base image is loaded, used for one cell and closed, twice;
// after each close the heap is back to what it was before the first load, to
// within retentionSlack. JLGO_HEAP_PROFILE names a file that receives the heap
// profile taken after the last close, to name what a failure retains.
//
// The bound: what a close may leave is the garbage collector's own state, the
// kernel's package-level tables that are keyed by type (not by VM) and the
// test binary's buffers: 5 and 7 MB measured after the first and the second
// close (heap 26 MB before). Without the fix the same run left 214 and 379 MB.
// The Base image is 1.5 to 2 GB, so 64 MB cannot hide it.
func TestBaseKernelCloseReleasesItsImage(t *testing.T) {
	img := baseImageBytes(t)
	const retentionSlack = 64 << 20
	goroutines := runtime.NumGoroutine()
	before := settledHeap()
	for i := 0; i < 2; i++ {
		k, err := LoadKernel(bytes.NewReader(img), LoadOptions{}, KernelOptions{CellOptions: CellOptions{Timeout: 20 * time.Minute, MaxAlloc: -1, MaxOutput: 8 << 20}})
		if err != nil {
			t.Fatal(err)
		}
		if r := k.Eval(context.Background(), `[1.0 2.0; 3.0 4.0] * [5.0 6.0; 7.0 8.0]`); r.Err != nil {
			t.Fatal(r.Err)
		}
		k.Close()
		k = nil
		after := settledHeap()
		t.Logf("load %d: heap before %d MB, after close %d MB", i+1, before>>20, after>>20)
		if after > before+retentionSlack {
			t.Errorf("after load %d and close the heap holds %d MB, %d MB above the %d MB before it (slack %d MB)", i+1, after>>20, (after-before)>>20, before>>20, retentionSlack>>20)
		}
		if g := runtime.NumGoroutine(); g > goroutines {
			t.Errorf("after load %d and close, %d goroutines run, %d before it", i+1, g, goroutines)
		}
	}
	if path := os.Getenv("JLGO_HEAP_PROFILE"); path != "" {
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := pprof.Lookup("heap").WriteTo(f, 0); err != nil {
			t.Fatal(err)
		}
	}
}

// baseImageBytes is the Base image: the file JLGO_BASE_IMAGE names (built by
// TestBuildImage at baseImageTag), else a fresh build.
func baseImageBytes(t *testing.T) []byte {
	t.Helper()
	if os.Getenv("JLGO_BASE") != "1" {
		t.Skip("set JLGO_BASE=1 to build julia's Base (several minutes)")
	}
	if path := os.Getenv("JLGO_BASE_IMAGE"); path != "" {
		img, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		fakeReleaseVersion(t, baseImageTag)
		return img
	}
	return buildBaseImage(t, baseImageTag)
}
