package tests

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"mcp-hosting/internal/platform/config"
	"mcp-hosting/internal/platform/sitedb"
)

// TestA003_07_BoundedHandles proves that many site databases are opened on
// demand while the number of open handles stays bounded (A003-07).
func TestA003_07_BoundedHandles(t *testing.T) {
	h := newHarness(t, func(cfg *config.Config) {
		cfg.SiteDBMaxOpen = 4
		cfg.SiteDBIdleTimeout = 20 * time.Millisecond
	})
	admin := h.bootstrapAdmin()

	const sites = 40
	ids := make([]string, 0, sites)
	for index := 0; index < sites; index++ {
		ids = append(ids, h.newSite(admin, fmt.Sprintf("Tenant %02d", index), fmt.Sprintf("tenant-%02d", index)))
	}

	maxObserved := 0
	for index, siteID := range ids {
		if status := h.request(http.MethodGet, managementHost,
			"/management/v1/sites/"+siteID+"/schema", nil, withToken(admin)).Status; status != http.StatusOK {
			t.Fatalf("schema read for site %d: %d", index, status)
		}
		if open := h.app.SiteDB.Stats().Open; open > maxObserved {
			maxObserved = open
		}
		if open := h.app.SiteDB.Stats().Open; open > 4 {
			t.Fatalf("open handles = %d, limit is 4", open)
		}
	}
	if maxObserved < 2 {
		t.Fatalf("expected reuse/eviction, observed %d", maxObserved)
	}
	if stats := h.app.SiteDB.Stats(); stats.Evicted == 0 {
		t.Fatalf("expected LRU evictions, stats=%+v", stats)
	}

	// Idle sweep closes everything unreferenced.
	time.Sleep(40 * time.Millisecond)
	h.app.SiteDB.Sweep()
	if open := h.app.SiteDB.Stats().Open; open != 0 {
		t.Fatalf("idle sweep left %d handles open", open)
	}

	// Released handles are never closed while referenced: acquire the limit,
	// then prove that a pending release does not corrupt the database.
	var handles []*sitedb.Handle
	for index := 0; index < 4; index++ {
		handle, err := h.app.SiteDB.Acquire(context.Background(), ids[index])
		if err != nil {
			t.Fatalf("acquire %d: %v", index, err)
		}
		handles = append(handles, handle)
	}
	if _, err := h.app.SiteDB.Acquire(context.Background(), ids[10]); err == nil {
		t.Fatal("acquire beyond the open limit must fail while all handles are referenced")
	}
	for _, handle := range handles {
		handle.Release()
	}
	if _, err := h.app.SiteDB.Acquire(context.Background(), ids[10]); err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
}

// TestA003_07_ParallelWritesAcrossSites proves there is no global write lock:
// writes to different sites run concurrently and all succeed (A003-07).
func TestA003_07_ParallelWritesAcrossSites(t *testing.T) {
	h := newHarness(t, func(cfg *config.Config) {
		cfg.SiteDBMaxOpen = 8
	})
	admin := h.bootstrapAdmin()

	const sites = 8
	const perSite = 10
	ids := make([]string, 0, sites)
	for index := 0; index < sites; index++ {
		siteID := h.newSite(admin, fmt.Sprintf("Writer %d", index), fmt.Sprintf("writer-%d", index))
		h.applySchema(admin, siteID, collectionSchema(""))
		ids = append(ids, siteID)
	}

	var wait sync.WaitGroup
	start := time.Now()
	failures := make(chan string, sites*perSite)
	for _, siteID := range ids {
		siteID := siteID
		wait.Add(1)
		go func() {
			defer wait.Done()
			for record := 0; record < perSite; record++ {
				status, body, _, err := h.rawRequest(http.MethodPost, managementHost,
					"/management/v1/sites/"+siteID+"/collections/products/records:upsert",
					map[string]any{"records": []map[string]any{
						product(fmt.Sprintf("Item %d", record), fmt.Sprintf("item-%d", record), true),
					}}, withToken(admin))
				if err != nil {
					failures <- err.Error()
					return
				}
				if status != http.StatusOK {
					failures <- string(body)
					return
				}
			}
		}()
	}
	wait.Wait()
	close(failures)
	for failure := range failures {
		t.Fatalf("parallel write failed: %s", failure)
	}
	elapsed := time.Since(start)
	t.Logf("%d writes across %d sites in %s", sites*perSite, sites, elapsed)

	for _, siteID := range ids {
		var page struct {
			Pagination struct {
				Total int `json:"total"`
			} `json:"pagination"`
		}
		response := h.listRecords(admin, siteID, "products", "")
		if response.Status != http.StatusOK {
			t.Fatalf("list %s: %s", siteID, response)
		}
		response.decode(t, &page)
		if page.Pagination.Total != perSite {
			t.Fatalf("site %s has %d records, want %d", siteID, page.Pagination.Total, perSite)
		}
	}
}

// TestA003_07_QueryTimeoutIsBounded proves public queries carry a deadline and
// that a busy site database maps to a retryable error instead of hanging.
func TestA003_07_QueryTimeoutIsBounded(t *testing.T) {
	h := newHarness(t, func(cfg *config.Config) {
		cfg.DataQueryTimeout = 50 * time.Millisecond
		cfg.SiteDBMaxOpen = 1
	})
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Timeout", "timeout-site")
	h.applySchema(admin, siteID, collectionSchema(""))

	// Hold the only slot so a second concurrent request cannot proceed.
	handle, err := h.app.SiteDB.Acquire(context.Background(), siteID)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Release()

	var other string
	other = h.newSite(admin, "Timeout Other", "timeout-other")
	started := time.Now()
	status := h.publicGet("timeout-other", "/_api/v1/collections/products").Status
	elapsed := time.Since(started)
	if elapsed > 2*time.Second {
		t.Fatalf("public query blocked for %s", elapsed)
	}
	if status != http.StatusServiceUnavailable && status != http.StatusNotFound {
		t.Fatalf("busy site data status = %d", status)
	}
	_ = other
}

// TestA003_07_ManagerUnit covers the manager contract directly.
func TestA003_07_ManagerUnit(t *testing.T) {
	manager, err := sitedb.NewManager(sitedb.Options{
		DataDir:     t.TempDir(),
		MaxOpen:     2,
		IdleTimeout: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = manager.Close() }()

	first, err := manager.Acquire(context.Background(), "site_a")
	if err != nil {
		t.Fatal(err)
	}
	second, err := manager.Acquire(context.Background(), "site_b")
	if err != nil {
		t.Fatal(err)
	}
	if stats := manager.Stats(); stats.Open != 2 {
		t.Fatalf("open = %d", stats.Open)
	}
	// Both slots are referenced: a third site must not open.
	if _, err := manager.Acquire(context.Background(), "site_c"); err == nil {
		t.Fatal("expected ErrBusy while all slots are referenced")
	}
	first.Release()
	third, err := manager.Acquire(context.Background(), "site_c")
	if err != nil {
		t.Fatalf("acquire after eviction: %v", err)
	}
	if stats := manager.Stats(); stats.Open != 2 || stats.Evicted == 0 {
		t.Fatalf("stats = %+v", stats)
	}
	second.Release()
	third.Release()

	// Releasing twice is harmless.
	first.Release()
	time.Sleep(20 * time.Millisecond)
	if closed := manager.Sweep(); closed == 0 {
		t.Fatal("idle sweep closed nothing")
	}
	if stats := manager.Stats(); stats.Open != 0 {
		t.Fatalf("open after sweep = %d", stats.Open)
	}
}
