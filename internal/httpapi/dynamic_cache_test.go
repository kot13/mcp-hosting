package httpapi

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// F3: the compiled-template cache must be bounded, must compile a release once
// even under concurrent first requests, and must cap concurrent compiles so
// untrusted deployments cannot monopolize the shared process.
func TestDynamicCacheIsBounded(t *testing.T) {
	c := newDynamicCacheStore(3)
	for i := 0; i < 10; i++ {
		c.store(fmt.Sprintf("dep_%d", i), &dynamicSite{})
	}
	if got := c.len(); got != 3 {
		t.Fatalf("cache size = %d, want 3 (eviction must keep the bound)", got)
	}
	// The most recent entries survive; the oldest are evicted.
	if _, ok := c.load("dep_9"); !ok {
		t.Fatal("most recent entry was evicted")
	}
	if _, ok := c.load("dep_0"); ok {
		t.Fatal("oldest entry was not evicted")
	}
}

func TestDynamicCacheCompilesOnce(t *testing.T) {
	c := newDynamicCacheStore(16)
	var builds int64
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			site, err := c.getOrBuild(context.Background(), "dep_same", func() (*dynamicSite, error) {
				atomic.AddInt64(&builds, 1)
				return &dynamicSite{}, nil
			})
			if err != nil || site == nil {
				t.Errorf("getOrBuild = %v, %v", site, err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := atomic.LoadInt64(&builds); got != 1 {
		t.Fatalf("compiled %d times for one release, want 1", got)
	}
}

func TestDynamicCacheCapsConcurrentCompiles(t *testing.T) {
	c := newDynamicCacheStore(16)
	var inFlight, peak int64
	var inner sync.WaitGroup
	inner.Add(24)
	for i := 0; i < 24; i++ {
		go func(i int) {
			defer inner.Done()
			_, _ = c.getOrBuild(context.Background(), fmt.Sprintf("dep_%d", i), func() (*dynamicSite, error) {
				cur := atomic.AddInt64(&inFlight, 1)
				for {
					p := atomic.LoadInt64(&peak)
					if cur <= p || atomic.CompareAndSwapInt64(&peak, p, cur) {
						break
					}
				}
				atomic.AddInt64(&inFlight, -1)
				return &dynamicSite{}, nil
			})
		}(i)
	}
	inner.Wait()
	if peak > int64(dynamicMaxConcurrentBuilds) {
		t.Fatalf("peak concurrent compiles = %d, cap = %d", peak, dynamicMaxConcurrentBuilds)
	}
}

// F3: a failed compile is not cached, but it must not poison later requests.
func TestDynamicCacheFailedBuildNotCached(t *testing.T) {
	c := newDynamicCacheStore(4)
	if _, err := c.getOrBuild(context.Background(), "dep_bad", func() (*dynamicSite, error) { return nil, fmt.Errorf("boom") }); err == nil {
		t.Fatal("expected build error")
	}
	calls := 0
	if _, err := c.getOrBuild(context.Background(), "dep_bad", func() (*dynamicSite, error) { calls++; return &dynamicSite{}, nil }); err != nil {
		t.Fatalf("retry after failure: %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected a single successful retry, got %d", calls)
	}
}

// Review P1: waiting for another request's cold compile must respect the
// request's cancellation. It used to block on the in-flight build regardless,
// holding the goroutine and its connection for the whole compile.
func TestColdCompileWaitIsCancellable(t *testing.T) {
	c := newDynamicCacheStore(16)
	release := make(chan struct{})
	started := make(chan struct{})
	go func() {
		_, _ = c.getOrBuild(context.Background(), "dep_cold", func() (*dynamicSite, error) {
			close(started)
			<-release
			return &dynamicSite{}, nil
		})
	}()
	<-started

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := c.getOrBuild(ctx, "dep_cold", func() (*dynamicSite, error) { return &dynamicSite{}, nil })
		done <- err
	}()
	// The waiter must abandon the wait when the request is cancelled.
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("waiter error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a cancelled request kept waiting for the cold compile")
	}
	close(release)
}
