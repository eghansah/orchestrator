package agent

import (
	"sync"
	"sync/atomic"
	"testing"
)

func TestKeyedMutexSerializesPerKey(t *testing.T) {
	var k keyedMutex
	var inside, maxInside atomic.Int32
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock := k.lock("w1")
			if n := inside.Add(1); n > maxInside.Load() {
				maxInside.Store(n)
			}
			inside.Add(-1)
			unlock()
		}()
	}
	wg.Wait()
	if maxInside.Load() != 1 {
		t.Fatalf("%d holders at once, want 1", maxInside.Load())
	}

	// Different keys don't block each other, and released keys are freed.
	u1 := k.lock("a")
	u2 := k.lock("b")
	u1()
	u2()
	if len(k.locks) != 0 {
		t.Fatalf("%d locks retained after release", len(k.locks))
	}
}
