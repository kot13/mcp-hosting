package mcpapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mcp-hosting/internal/platform/content"
	"mcp-hosting/internal/platform/media"
	"mcp-hosting/internal/platform/schemacontract"
	"mcp-hosting/internal/platform/sitedb"
	"mcp-hosting/internal/security"
)

// --- confirmation tokens (ADR-0023 §6) ------------------------------------

type confirmPayload struct {
	Version     string `json:"v"`
	PrincipalID string `json:"p"`
	SiteID      string `json:"s"`
	Collection  string `json:"c"`
	IDsHash     string `json:"h"`
	Revision    int    `json:"r"`
	ExpiresUnix int64  `json:"e"`
}

// issueConfirmation signs a token bound to the principal, site, collection,
// exact id set, schema revision and expiry.
func (s *Service) issueConfirmation(principalID, siteID, collection string, ids []string, revision int) (string, time.Time) {
	expires := s.deps.Now().UTC().Add(s.deps.Config.MCPConfirmTTL)
	payload := confirmPayload{
		Version: "v1", PrincipalID: principalID, SiteID: siteID, Collection: collection,
		IDsHash: hashIDs(ids), Revision: revision, ExpiresUnix: expires.Unix(),
	}
	encoded, _ := json.Marshal(payload)
	body := base64.RawURLEncoding.EncodeToString(encoded)
	return body + "." + base64.RawURLEncoding.EncodeToString(s.confirmMAC(body)), expires
}

// verifyConfirmation checks the signature, expiry and binding.
func (s *Service) verifyConfirmation(token, principalID, siteID, collection string, ids []string, revision int) error {
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return newError("confirmation_invalid", "confirmation token is malformed")
	}
	expected := s.confirmMAC(parts[0])
	actual, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || !hmac.Equal(expected, actual) {
		return newError("confirmation_invalid", "confirmation token signature is invalid")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return newError("confirmation_invalid", "confirmation token is malformed")
	}
	var payload confirmPayload
	if err := json.Unmarshal(decoded, &payload); err != nil {
		return newError("confirmation_invalid", "confirmation token is malformed")
	}
	if payload.Version != "v1" {
		return newError("confirmation_invalid", "confirmation token version is not supported")
	}
	if s.deps.Now().UTC().Unix() > payload.ExpiresUnix {
		return newError("confirmation_invalid", "confirmation token has expired; run the dry-run again")
	}
	switch {
	case payload.PrincipalID != principalID:
		return newError("confirmation_invalid", "confirmation token belongs to another principal")
	case payload.SiteID != siteID:
		return newError("confirmation_invalid", "confirmation token belongs to another site")
	case payload.Collection != collection:
		return newError("confirmation_invalid", "confirmation token belongs to another collection")
	case payload.IDsHash != hashIDs(ids):
		return newError("confirmation_invalid", "confirmation token was issued for a different set of records")
	case payload.Revision != revision:
		return newError("confirmation_invalid", "the schema revision changed; run the dry-run again")
	}
	return nil
}

func (s *Service) confirmMAC(payload string) []byte {
	mac := hmac.New(sha256.New, s.deps.SigningKey)
	mac.Write([]byte("mcp-confirm|" + payload))
	return mac.Sum(nil)
}

func hashIDs(ids []string) string {
	copied := append([]string{}, ids...)
	sort.Strings(copied)
	sum := sha256.Sum256([]byte(strings.Join(copied, "\x00")))
	return hex.EncodeToString(sum[:])
}

// --- content tools ---------------------------------------------------------

type listCollectionsInput struct {
	SiteID string `json:"site_id" jsonschema:"site identifier"`
}

type collectionSchemaInput struct {
	SiteID     string `json:"site_id" jsonschema:"site identifier"`
	Collection string `json:"collection" jsonschema:"collection name, for example products"`
}

type schemaDeclarationInput struct {
	SiteID           string         `json:"site_id" jsonschema:"site identifier"`
	ExpectedRevision int            `json:"expected_revision" jsonschema:"current schema revision from list_collections; a mismatch is rejected"`
	Schema           map[string]any `json:"schema" jsonschema:"full collections declaration (schema_version 1) after the change"`
}

type applySchemaInput struct {
	SiteID           string `json:"site_id" jsonschema:"site identifier"`
	PlanID           string `json:"plan_id" jsonschema:"plan id returned by plan_schema_change"`
	ExpectedRevision int    `json:"expected_revision,omitempty" jsonschema:"base revision the plan was built on"`
}

type listRecordsInput struct {
	SiteID     string            `json:"site_id" jsonschema:"site identifier"`
	Collection string            `json:"collection" jsonschema:"collection name"`
	Limit      int               `json:"limit,omitempty" jsonschema:"page size (default 20, max 100)"`
	Offset     int               `json:"offset,omitempty" jsonschema:"pagination offset"`
	Sort       string            `json:"sort,omitempty" jsonschema:"sort field, prefix with - for descending"`
	Filter     map[string]string `json:"filter,omitempty" jsonschema:"equality filters on declared fields"`
}

type getRecordInput struct {
	SiteID     string `json:"site_id" jsonschema:"site identifier"`
	Collection string `json:"collection" jsonschema:"collection name"`
	RecordID   string `json:"record_id" jsonschema:"record id"`
}

type upsertRecordsInput struct {
	SiteID         string           `json:"site_id" jsonschema:"site identifier"`
	Collection     string           `json:"collection" jsonschema:"collection name"`
	Records        []map[string]any `json:"records" jsonschema:"1-100 records; include id to update or set match_field to look up by a unique value"`
	MatchField     string           `json:"match_field,omitempty" jsonschema:"optional unique collection field used to find records; each record supplies a non-null value and omits id"`
	Partial        bool             `json:"partial,omitempty" jsonschema:"keep fields that are not provided in an update"`
	IdempotencyKey string           `json:"idempotency_key,omitempty" jsonschema:"optional idempotency key"`
}

type deleteRecordsInput struct {
	SiteID       string   `json:"site_id" jsonschema:"site identifier"`
	Collection   string   `json:"collection" jsonschema:"collection name"`
	IDs          []string `json:"ids" jsonschema:"explicit record ids (1-100); filters and natural language are not accepted"`
	ConfirmToken string   `json:"confirm_token,omitempty" jsonschema:"token from the dry-run; omit to run the dry-run and receive impact plus token"`
}

func (s *Service) registerContentTools(server *mcp.Server, principal security.Principal) {
	addTool(s, server, principal, security.ScopeSitesRead, &mcp.Tool{
		Name:        "list_collections",
		Description: "List collections of a site with the effective schema revision. Use the revision as expected_revision when planning changes.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, in listCollectionsInput) (map[string]any, error) {
		if _, err := s.authorizeSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		revision, err := s.deps.Content.Schema(ctx, in.SiteID)
		if err != nil {
			return nil, err
		}
		items := make([]map[string]any, 0, len(revision.Schema.Collections))
		for _, collection := range revision.Schema.Collections {
			items = append(items, collectionSummary(collection))
		}
		return map[string]any{
			"site_id": in.SiteID, "revision": revision.Revision,
			"source": revision.Source, "items": items,
		}, nil
	})

	addTool(s, server, principal, security.ScopeSitesRead, &mcp.Tool{
		Name:        "get_collection_schema",
		Description: "Read one collection declaration: field types, constraints and public read policy.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, in collectionSchemaInput) (map[string]any, error) {
		if _, err := s.authorizeSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		collection, revision, err := s.deps.Content.Collection(ctx, in.SiteID, in.Collection)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"site_id": in.SiteID, "revision": revision,
			"collection": collection,
		}, nil
	})

	addTool(s, server, principal, security.ScopeSitesWrite, &mcp.Tool{
		Name:        "plan_schema_change",
		Description: "Plan a schema change without writing. Returns the diff, impact, confirmations and a plan id. Only additive changes are allowed; destructive changes return unsupported_change with the rejected items.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, in schemaDeclarationInput) (map[string]any, error) {
		if _, err := s.authorizeSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		declaration, marshalErr := json.Marshal(in.Schema)
		if marshalErr != nil {
			return nil, &apiError{Code: "validation_failed", Message: "schema could not be encoded"}
		}
		plan, err := s.deps.Content.PlanChange(ctx, in.SiteID, in.ExpectedRevision, declaration)
		if err != nil {
			var contentErr *content.SchemaConflictError
			switch {
			case errors.As(err, &contentErr):
				return nil, &apiError{
					Code: "unsupported_change", Message: "schema change is not supported",
					Details: map[string]any{"rejected": changesDTO(contentErr.Destructive), "base_revision": contentErr.BaseRevision},
				}
			case errors.Is(err, content.ErrAccessChange):
				return nil, &apiError{
					Code:    "access_change_requires_explicit_apply",
					Message: "public access changes require an explicit access call, not a schema migration",
					Details: map[string]any{"access_changes": changesDTO(plan.Diff.AccessChanges)},
				}
			}
			return nil, err
		}
		return map[string]any{
			"site_id": in.SiteID, "plan_id": plan.ID, "status": plan.Status,
			"base_revision": plan.BaseRevision, "target_revision": plan.TargetRevision,
			"diff": plan.Diff, "impact": plan.Impact, "confirmations": plan.Confirmations,
			"expires_at": plan.ExpiresAt.UTC().Format(time.RFC3339),
		}, nil
	})

	addTool(s, server, principal, security.ScopeSitesWrite, &mcp.Tool{
		Name:        "apply_schema_change",
		Description: "Apply a previously planned schema change in one transaction. Repeating the same plan id is idempotent; a stale revision returns stale_schema_revision.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: boolPtr(false), IdempotentHint: true},
	}, func(ctx context.Context, in applySchemaInput) (map[string]any, error) {
		if _, err := s.authorizeSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		revision, diff, err := s.deps.Content.ApplyPlan(ctx, in.SiteID, in.PlanID, in.ExpectedRevision)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"site_id": in.SiteID, "applied": true, "revision": revision.Revision,
			"source": revision.Source, "diff": diff,
		}, nil
	})

	addTool(s, server, principal, security.ScopeSitesRead, &mcp.Tool{
		Name:        "list_records",
		Description: "List records of a collection with management visibility (all fields), bounded pagination and equality filters.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, in listRecordsInput) (map[string]any, error) {
		if _, err := s.authorizeSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		limit := in.Limit
		if limit <= 0 {
			limit = 20
		}
		if limit > 100 {
			limit = 100
		}
		sortField := strings.TrimSpace(in.Sort)
		desc := strings.HasPrefix(sortField, "-")
		sortField = strings.TrimPrefix(sortField, "-")
		records, total, err := s.deps.Content.ListRecords(ctx, in.SiteID, in.Collection, content.RecordQuery{
			Filters: in.Filter, Sort: sortField, Desc: desc, Limit: limit, Offset: in.Offset,
		})
		if err != nil {
			return nil, err
		}
		items := make([]map[string]any, 0, len(records))
		for _, record := range records {
			items = append(items, record.API())
		}
		return map[string]any{
			"site_id": in.SiteID, "collection": in.Collection, "items": items,
			"pagination": map[string]any{
				"limit": limit, "offset": in.Offset, "total": total,
				"has_more": in.Offset+len(items) < total,
			},
		}, nil
	})

	addTool(s, server, principal, security.ScopeSitesRead, &mcp.Tool{
		Name:        "get_record",
		Description: "Read one record by id (management visibility).",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, in getRecordInput) (map[string]any, error) {
		if _, err := s.authorizeSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		record, err := s.deps.Content.GetRecord(ctx, in.SiteID, in.Collection, in.RecordID)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"site_id": in.SiteID, "collection": in.Collection, "record": record.API(),
		}, nil
	})

	addTool(s, server, principal, security.ScopeSitesWrite, &mcp.Tool{
		Name:        "upsert_records",
		Description: "Create or update 1-100 records atomically. Values follow the collection schema; decimals are canonical strings. Any invalid record rolls back the whole batch.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: boolPtr(false), IdempotentHint: true},
	}, func(ctx context.Context, in upsertRecordsInput) (map[string]any, error) {
		if _, err := s.authorizeSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		inputs := make([]content.UpsertRecord, 0, len(in.Records))
		for _, record := range in.Records {
			input := content.UpsertRecord{Fields: map[string]json.RawMessage{}}
			if rawID, ok := record["id"]; ok {
				id, ok := rawID.(string)
				if !ok {
					return nil, &apiError{Code: "validation_failed", Message: "record id must be a string", Details: map[string]any{"field": "id"}}
				}
				input.ID = id
			}
			for key, value := range record {
				if key == "id" {
					continue
				}
				encoded, err := json.Marshal(value)
				if err != nil {
					return nil, &apiError{Code: "validation_failed", Message: "record field could not be encoded",
						Details: map[string]any{"field": key}}
				}
				input.Fields[key] = encoded
			}
			inputs = append(inputs, input)
		}
		key := strings.TrimSpace(in.IdempotencyKey)
		hash := ""
		if key != "" {
			payload := map[string]any{
				"site_id": in.SiteID, "collection": in.Collection,
				"records": in.Records, "partial": in.Partial,
			}
			if in.MatchField != "" {
				payload["match_field"] = in.MatchField
			}
			hash = canonicalHash(payload)
		}
		records, _, err := s.deps.Content.UpsertRecordsIdempotent(ctx, in.SiteID, in.Collection,
			principal.ID, key, hash, inputs, in.Partial, in.MatchField)
		if err != nil {
			return nil, err
		}
		items := make([]map[string]any, 0, len(records))
		for _, record := range records {
			items = append(items, record.API())
		}
		return map[string]any{
			"site_id": in.SiteID, "collection": in.Collection, "items": items, "count": len(items),
		}, nil
	})

	addTool(s, server, principal, security.ScopeSitesWrite, &mcp.Tool{
		Name:        "delete_records",
		Description: "Delete 1-100 records by explicit id. Without confirm_token this is a dry-run that returns the impact and a short-lived token bound to this principal, site, collection, id set and schema revision. Records referenced by a relation cannot be deleted.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: boolPtr(true), IdempotentHint: false},
	}, func(ctx context.Context, in deleteRecordsInput) (map[string]any, error) {
		if _, err := s.authorizeSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		if len(in.IDs) == 0 || len(in.IDs) > 100 {
			return nil, &apiError{Code: "validation_failed", Message: "ids must contain between 1 and 100 record ids",
				Details: map[string]any{"field": "ids"}}
		}
		revision, err := s.deps.Content.Schema(ctx, in.SiteID)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(in.ConfirmToken) == "" {
			existing := 0
			for _, id := range in.IDs {
				if _, err := s.deps.Content.GetRecord(ctx, in.SiteID, in.Collection, id); err == nil {
					existing++
				}
			}
			token, expires := s.issueConfirmation(principal.ID, in.SiteID, in.Collection, in.IDs, revision.Revision)
			return map[string]any{
				"site_id": in.SiteID, "collection": in.Collection, "deleted": 0,
				"confirmation_required": true,
				"impact": map[string]any{
					"records": existing, "requested": len(in.IDs),
					"revision": revision.Revision, "irreversible": true,
				},
				"confirmation_token": token,
				"expires_at":         expires.UTC().Format(time.RFC3339),
				"hint":               "review the impact, then repeat the same call with confirm_token",
			}, nil
		}
		if err := s.verifyConfirmation(in.ConfirmToken, principal.ID, in.SiteID, in.Collection, in.IDs, revision.Revision); err != nil {
			return nil, err
		}
		if err := s.deps.Content.DeleteRecords(ctx, in.SiteID, in.Collection, in.IDs, true); err != nil {
			return nil, err
		}
		return map[string]any{
			"site_id": in.SiteID, "collection": in.Collection,
			"deleted": len(in.IDs), "confirmed": true,
		}, nil
	})
}

func collectionSummary(collection schemacontract.Collection) map[string]any {
	fields := make([]string, 0, len(collection.Fields))
	for name := range collection.Fields {
		fields = append(fields, name)
	}
	sort.Strings(fields)
	return map[string]any{
		"name": collection.Name, "fields": fields,
		"public_read": collection.Access.PublicRead != nil,
	}
}

func changesDTO(changes []schemacontract.Change) []map[string]any {
	out := make([]map[string]any, 0, len(changes))
	for _, change := range changes {
		out = append(out, map[string]any{
			"kind": change.Kind, "collection": change.Collection,
			"field": change.Field, "detail": change.Detail,
		})
	}
	return out
}

// --- media tools -----------------------------------------------------------

type prepareMediaInput struct {
	SiteID    string `json:"site_id" jsonschema:"site identifier"`
	MIME      string `json:"mime" jsonschema:"media type from the allowlist, for example image/png"`
	SizeBytes int64  `json:"size_bytes" jsonschema:"exact object size in bytes"`
	SHA256    string `json:"sha256" jsonschema:"lowercase hex SHA-256 of the file"`
}

type listMediaInput struct {
	SiteID string `json:"site_id" jsonschema:"site identifier"`
	Limit  int    `json:"limit,omitempty" jsonschema:"page size (default 50, max 100)"`
}

type deleteMediaInput struct {
	SiteID  string `json:"site_id" jsonschema:"site identifier"`
	MediaID string `json:"media_id" jsonschema:"media identifier"`
}

func (s *Service) registerMediaTools(server *mcp.Server, principal security.Principal) {
	addTool(s, server, principal, security.ScopeSitesWrite, &mcp.Tool{
		Name:        "prepare_media_upload",
		Description: "Prepare a media upload and receive a short-lived upload URL. SVG and active content are rejected; objects stay private until published through the management API.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: boolPtr(false), IdempotentHint: true},
	}, func(ctx context.Context, in prepareMediaInput) (map[string]any, error) {
		if _, err := s.authorizeSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		result, err := s.deps.Media.Prepare(ctx, in.SiteID, in.MIME, in.SizeBytes, in.SHA256)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"site_id": in.SiteID, "media_id": result.MediaID,
			"upload_url": result.UploadURL, "upload_token": result.Token,
			"max_bytes": result.MaxBytes, "expires_at": result.ExpiresAt.UTC().Format(time.RFC3339),
			"upload_method": "PUT",
			"note":          "upload the bytes with HTTP PUT; the object stays private until published",
		}, nil
	})

	addTool(s, server, principal, security.ScopeSitesRead, &mcp.Tool{
		Name:        "list_media",
		Description: "List media objects of a site with size, MIME, checksum and publication state.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, in listMediaInput) (map[string]any, error) {
		if _, err := s.authorizeSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		limit := in.Limit
		if limit <= 0 {
			limit = 50
		}
		if limit > 100 {
			limit = 100
		}
		objects, err := s.deps.Media.List(ctx, in.SiteID, limit)
		if err != nil {
			return nil, err
		}
		items := make([]map[string]any, 0, len(objects))
		for _, object := range objects {
			items = append(items, mediaObjectDTO(object))
		}
		return map[string]any{"site_id": in.SiteID, "items": items, "limit": limit}, nil
	})

	addTool(s, server, principal, security.ScopeSitesWrite, &mcp.Tool{
		Name:        "delete_media",
		Description: "Delete an unreferenced media object. Objects referenced by a record are rejected with media_referenced.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: boolPtr(true), IdempotentHint: false},
	}, func(ctx context.Context, in deleteMediaInput) (map[string]any, error) {
		if _, err := s.authorizeSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		if err := s.deps.Media.Delete(ctx, in.SiteID, in.MediaID); err != nil {
			return nil, err
		}
		return map[string]any{"site_id": in.SiteID, "media_id": in.MediaID, "deleted": true}, nil
	})
}

func mediaObjectDTO(object media.Object) map[string]any {
	out := map[string]any{
		"id": object.ID, "mime": object.MIME, "size": object.Size,
		"sha256": object.SHA256, "public": object.Public, "ref_count": object.RefCount,
		"created_at": object.CreatedAt.UTC().Format(time.RFC3339),
	}
	if object.Public {
		out["url"] = "/_media/" + object.ID
	}
	return out
}

var (
	_ = sitedb.ErrNotFound
	_ = strconv.Itoa
	_ = fmt.Sprintf
) // keep imports stable during refactors
