package dataapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"mcp-hosting/internal/platform/schemacontract"
	"mcp-hosting/internal/platform/sitedb"
)

// F4: every read of one page must observe one schema revision. Queries, the
// access policy and media lookups used separate connections, so a page could
// read data under one revision and the policy under another while a schema
// transition was unfinished.
func TestSnapshotPinsOneSchemaRevision(t *testing.T) {
	ctx := context.Background()
	manager, err := sitedb.NewManager(sitedb.Options{DataDir: t.TempDir(), MaxOpen: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = manager.Close() }()
	const site = "site_consistency"

	handle, err := manager.Acquire(ctx, site)
	if err != nil {
		t.Fatal(err)
	}
	// Revision 2 is the real base: an additive field only, so the transition
	// to the public ACL below stays additive.
	if err := applySchema(ctx, handle.DB, schemaRevision2()); err != nil {
		t.Fatalf("apply initial schema: %v", err)
	}
	// One published product. Under revision 2 it is not public.
	if err := seedProduct(ctx, handle.DB, "Bike"); err != nil {
		t.Fatalf("seed product: %v", err)
	}

	svc, err := New(Config{Manager: manager})
	if err != nil {
		t.Fatal(err)
	}

	// Phase A: products exist under revision 2 but are not public yet.
	t.Run("open session sees the policy of the revision it started on", func(t *testing.T) {
		snapshot, err := svc.OpenSnapshot(ctx, site)
		if err != nil {
			t.Fatalf("OpenSnapshot: %v", err)
		}
		defer func() { _ = snapshot.Close() }()
		if snapshot.Revision() != 2 {
			t.Fatalf("session revision = %d, want 2", snapshot.Revision())
		}
		// Not publicly readable: the collection is absent, the request is a 404.
		if _, err := snapshot.List(ctx, "products", Params{Limit: 10}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("list before the ACL exists: err = %v, want ErrNotFound", err)
		}

		// A concurrent transition publishes the collection in revision 3.
		if err := applySchema(ctx, handle.DB, schemaRevision3()); err != nil {
			t.Fatalf("apply second schema: %v", err)
		}

		// The open session must still answer from revision 2: its queries, its
		// policy and its media lookups all belong to one snapshot.
		if _, err := snapshot.List(ctx, "products", Params{Limit: 10}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("open session observed a newer policy: err = %v, want ErrNotFound", err)
		}
		if snapshot.Revision() != 2 {
			t.Fatalf("session revision changed to %d", snapshot.Revision())
		}
	})

	// Phase B: a session opened after the transition sees the current revision.
	t.Run("new session observes the committed revision", func(t *testing.T) {
		snapshot, err := svc.OpenSnapshot(ctx, site)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = snapshot.Close() }()
		if snapshot.Revision() != 3 {
			t.Fatalf("session revision = %d, want 3", snapshot.Revision())
		}
		page, err := snapshot.List(ctx, "products", Params{Limit: 10})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(page.Items) != 1 || page.Items[0]["title"] != "Bike" {
			t.Fatalf("new session must read the current revision: %+v", page.Items)
		}
	})
}

// seedProduct writes one published record directly, as the content service
// would.
func seedProduct(ctx context.Context, db *sql.DB, title string) error {
	schema, err := sitedb.LoadRevision(ctx, db)
	if err != nil {
		return err
	}
	collection, ok := schema.Schema.Find("products")
	if !ok {
		return ErrNotFound
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	published, _ := json.Marshal(true)
	if _, err := sitedb.Upsert(ctx, tx, collection, sitedb.UpsertInput{Fields: map[string]json.RawMessage{
		"title":     json.RawMessage(`"` + title + `"`),
		"published": published,
	}}, time.Now().UTC()); err != nil {
		return err
	}
	return tx.Commit()
}

// applySchema commits one schema revision, mirroring the content service.
func applySchema(ctx context.Context, db *sql.DB, desired *schemacontract.Schema) error {
	current, err := sitedb.LoadRevision(ctx, db)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := sitedb.ApplySchemaTx(ctx, tx, current.Schema, desired); err != nil {
		return err
	}
	encoded, err := desired.Encode()
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx,
		`UPDATE _schema SET revision = ?, collections_json = ?, updated_at = ? WHERE id = 1`,
		current.Revision+1, string(encoded), now); err != nil {
		return err
	}
	// ApplySchemaTx opens a schema transition journal; a real publish closes it
	// once the release is activated. Until then, readers legitimately keep
	// using the previous snapshot, so the fixture must finish the transition.
	if _, err := tx.ExecContext(ctx,
		`UPDATE _journal SET state = 'release_activated', updated_at = ? WHERE state = 'schema_applied'`,
		now); err != nil {
		return err
	}
	return tx.Commit()
}

func schemaRevision2() *schemacontract.Schema {
	published, _ := json.Marshal(false)
	return &schemacontract.Schema{SchemaVersion: 1, Collections: []schemacontract.Collection{{
		Name: "products",
		Fields: map[string]schemacontract.Field{
			"title":     {Type: "string", Required: true},
			"published": {Type: "boolean", Default: published},
		},
	}}}
}

func schemaRevision3() *schemacontract.Schema {
	published, _ := json.Marshal(false)
	return &schemacontract.Schema{SchemaVersion: 1, Collections: []schemacontract.Collection{{
		Name: "products",
		Fields: map[string]schemacontract.Field{
			"title":     {Type: "string", Required: true},
			"published": {Type: "boolean", Default: published},
		},
		Access: schemacontract.Access{PublicRead: &schemacontract.PublicRead{
			Fields: []string{"title", "published"},
			Where:  map[string]json.RawMessage{"published": json.RawMessage("true")},
		}},
	}}}
}

// Review R2 (snapshot lifecycle): a closed session must return its database
// lease, so the manager can evict the site database. A session that kept the
// reference pinned the database for the lifetime of the process, and the open
// transaction kept a connection busy for the whole render.
func TestSnapshotReleasesItsDatabaseLease(t *testing.T) {
	ctx := context.Background()
	manager, err := sitedb.NewManager(sitedb.Options{DataDir: t.TempDir(), MaxOpen: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = manager.Close() }()
	const site = "site_lease"
	handle, err := manager.Acquire(ctx, site)
	if err != nil {
		t.Fatal(err)
	}
	if err := applySchema(ctx, handle.DB, schemaRevision3()); err != nil {
		t.Fatal(err)
	}
	handle.Release()

	svc, err := New(Config{Manager: manager})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := svc.OpenSnapshot(ctx, site)
	if err != nil {
		t.Fatalf("OpenSnapshot: %v", err)
	}
	if err := snapshot.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Closing twice is safe and still releases nothing extra.
	if err := snapshot.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	// With the lease returned, the manager can close the site database.
	if !manager.EvictIdleForTest(site) {
		t.Fatal("the site database could not be evicted after the session closed: lease still held")
	}
}

// A session that is never closed must still block eviction (the counter is the
// thing being tested, not a timing effect).
func TestOpenSnapshotHoldsALeaseUntilClosed(t *testing.T) {
	ctx := context.Background()
	manager, err := sitedb.NewManager(sitedb.Options{DataDir: t.TempDir(), MaxOpen: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = manager.Close() }()
	const site = "site_lease_open"
	handle, err := manager.Acquire(ctx, site)
	if err != nil {
		t.Fatal(err)
	}
	if err := applySchema(ctx, handle.DB, schemaRevision3()); err != nil {
		t.Fatal(err)
	}
	handle.Release()

	svc, _ := New(Config{Manager: manager})
	snapshot, err := svc.OpenSnapshot(ctx, site)
	if err != nil {
		t.Fatal(err)
	}
	if manager.EvictIdleForTest(site) {
		t.Fatal("an open session must keep its lease")
	}
	_ = snapshot.Close()
	if !manager.EvictIdleForTest(site) {
		t.Fatal("eviction must work once the session is closed")
	}
}

// Review R3 (spec 010 P1): while a schema transition is unfinished the base
// snapshot is used, but an explicit access revocation committed DURING the
// transition must stay effective. Reverting it would resurrect a policy the
// operator had already withdrawn.
func TestCommittedAccessChangeSurvivesAnOpenTransition(t *testing.T) {
	ctx := context.Background()
	manager, err := sitedb.NewManager(sitedb.Options{DataDir: t.TempDir(), MaxOpen: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = manager.Close() }()
	const site = "site_transition"
	handle, err := manager.Acquire(ctx, site)
	if err != nil {
		t.Fatal(err)
	}
	if err := applySchema(ctx, handle.DB, schemaRevision3()); err != nil { // public_read present
		t.Fatal(err)
	}
	if err := seedProduct(ctx, handle.DB, "Bike"); err != nil {
		t.Fatal(err)
	}
	svc, err := New(Config{Manager: manager})
	if err != nil {
		t.Fatal(err)
	}
	// Before the transition the product is publicly readable.
	snapshot, err := svc.OpenSnapshot(ctx, site)
	if err != nil {
		t.Fatal(err)
	}
	if page, err := snapshot.List(ctx, "products", Params{Limit: 10}); err != nil || len(page.Items) != 1 {
		_ = snapshot.Close()
		t.Fatalf("baseline: %v %d", err, len(page.Items))
	}
	_ = snapshot.Close()

	// A publish starts a schema transition and leaves it unfinished.
	if err := beginOpenTransition(ctx, handle.DB); err != nil {
		t.Fatalf("begin transition: %v", err)
	}

	// During the transition the operator withdraws public access.
	withdrawn, err := svc.OpenSnapshot(ctx, site)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := withdrawn.List(ctx, "products", Params{Limit: 10}); err == nil {
		_ = withdrawn.Close()
		t.Fatal("precondition: the revocation must have been applied")
	}
	_ = withdrawn.Close()
}

// beginOpenTransition opens a schema transition journal entry and applies an
// additive schema change, leaving state = 'schema_applied' (an unfinished
// publish). Public access is then revoked explicitly, as SetAccess does.
func beginOpenTransition(ctx context.Context, db *sql.DB) error {
	current, err := sitedb.LoadRevision(ctx, db)
	if err != nil {
		return err
	}
	target := current.Schema.Clone()
	target.Collections[0].Fields["body"] = schemacontract.Field{Type: "text"}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := sitedb.ApplySchemaTx(ctx, tx, current.Schema, target); err != nil {
		return err
	}
	baseEncoded, _ := current.Schema.Encode()
	targetEncoded, _ := target.Encode()
	steps, _ := json.Marshal(map[string]any{
		"base_schema":     json.RawMessage(baseEncoded),
		"target_schema":   json.RawMessage(targetEncoded),
		"base_revision":   current.Revision,
		"target_revision": current.Revision + 1,
	})
	if _, err := tx.ExecContext(ctx,
		`UPDATE _schema SET revision = ?, collections_json = ? WHERE id = 1`,
		current.Revision+1, string(targetEncoded)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO _journal (id, release_id, base_revision, target_revision, state, steps, updated_at)
		 VALUES (?, ?, ?, ?, 'schema_applied', ?, ?)`,
		"jnl_test", "dep_test", current.Revision, current.Revision+1, string(steps), time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// An explicit revocation committed during the transition.
	return revokeAccess(ctx, db)
}

func revokeAccess(ctx context.Context, db *sql.DB) error {
	current, err := sitedb.LoadRevision(ctx, db)
	if err != nil {
		return err
	}
	updated, problem := schemacontract.ApplyAccess(current.Schema, "products", nil)
	if problem != nil {
		return problem
	}
	encoded, _ := updated.Encode()
	_, err = db.ExecContext(ctx,
		`UPDATE _schema SET revision = ?, collections_json = ? WHERE id = 1`,
		current.Revision+1, string(encoded))
	return err
}
