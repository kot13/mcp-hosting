package mcpapi

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mcp-hosting/internal/platform/bundle"
	"mcp-hosting/internal/platform/deploy"
	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/platform/site"
	"mcp-hosting/internal/security"
)

type prepareDeploymentInput struct {
	SiteID         string `json:"site_id" jsonschema:"site identifier"`
	SizeBytes      int64  `json:"size_bytes" jsonschema:"exact size of the ZIP in bytes"`
	SHA256         string `json:"sha256" jsonschema:"lowercase hex SHA-256 of the ZIP"`
	IdempotencyKey string `json:"idempotency_key,omitempty" jsonschema:"optional idempotency key"`
}

type deploymentIDInput struct {
	SiteID         string `json:"site_id" jsonschema:"site identifier"`
	DeploymentID   string `json:"deployment_id" jsonschema:"deployment identifier"`
	IdempotencyKey string `json:"idempotency_key,omitempty" jsonschema:"optional idempotency key"`
}

type publishDeploymentInput struct {
	SiteID                     string `json:"site_id" jsonschema:"site identifier"`
	DeploymentID               string `json:"deployment_id" jsonschema:"deployment to activate"`
	ExpectedActiveDeploymentID string `json:"expected_active_deployment_id,omitempty" jsonschema:"current active deployment id, or empty/null for the first publish; a mismatch prevents the switch"`
	IdempotencyKey             string `json:"idempotency_key,omitempty" jsonschema:"optional idempotency key"`
}

type rollbackDeploymentInput struct {
	SiteID                     string `json:"site_id" jsonschema:"site identifier"`
	DeploymentID               string `json:"deployment_id" jsonschema:"previous deployment to activate"`
	ExpectedActiveDeploymentID string `json:"expected_active_deployment_id" jsonschema:"current active deployment id from get_site"`
	IdempotencyKey             string `json:"idempotency_key,omitempty" jsonschema:"optional idempotency key"`
}

type listDeploymentsInput struct {
	SiteID string `json:"site_id" jsonschema:"site identifier"`
	Limit  int    `json:"limit,omitempty" jsonschema:"maximum deployments to return (default 20, max 100)"`
}

func (s *Service) registerDeploymentTools(server *mcp.Server, principal security.Principal) {
	addTool(s, server, principal, security.ScopeSitesWrite, &mcp.Tool{
		Name:        "prepare_deployment",
		Description: "Register an intended bundle (size + SHA-256) and receive a short-lived upload URL and scoped token. Upload the ZIP with an HTTP PUT; the token only authorizes that one upload.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: boolPtr(false), IdempotentHint: true},
	}, func(ctx context.Context, in prepareDeploymentInput) (map[string]any, error) {
		if _, err := s.authorizeSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		result, err := s.deps.Deployments.Prepare(ctx, principal, in.SiteID, deploy.PrepareInput{
			SizeBytes: in.SizeBytes, SHA256: in.SHA256, RequestID: requestIDFromContext(ctx),
			Idempotency: s.deployIdempotency(principal, "mcp.prepare_deployment", map[string]any{
				"site_id": in.SiteID, "size_bytes": in.SizeBytes, "sha256": in.SHA256,
				"idempotency_key": in.IdempotencyKey,
			}),
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"site_id":       in.SiteID,
			"deployment":    deploymentDTO(result.Deployment),
			"upload_url":    "/management/v1/uploads/" + result.UploadToken,
			"upload_token":  result.UploadToken,
			"max_bytes":     result.Deployment.RequestedSizeBytes,
			"expires_at":    timeOrEmpty(result.Deployment.ExpiresAt),
			"upload_method": "PUT",
			"note":          "upload the ZIP bytes with HTTP PUT to upload_url; do not log or commit the token",
		}, nil
	})

	addTool(s, server, principal, security.ScopeSitesWrite, &mcp.Tool{
		Name:        "validate_deployment",
		Description: "Validate the uploaded bundle and materialize the immutable release. Returns a structured validation report; invalid bundles become failed and never affect the active release.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: boolPtr(false), IdempotentHint: true},
	}, func(ctx context.Context, in deploymentIDInput) (map[string]any, error) {
		if _, err := s.authorizeSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		result, err := s.deps.Deployments.Validate(ctx, principal, in.SiteID, in.DeploymentID, requestIDFromContext(ctx))
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"site_id":    in.SiteID,
			"deployment": deploymentDTO(result.Deployment),
			"validation": validationReport(result.Report),
			"valid":      result.Report.Valid,
		}, nil
	})

	addTool(s, server, principal, security.ScopeSitesRead, &mcp.Tool{
		Name:        "get_deployment",
		Description: "Read one deployment: state, manifest, file count, validation report and error.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, in deploymentIDInput) (map[string]any, error) {
		found, err := s.deps.Deployments.Get(ctx, principal, in.SiteID, in.DeploymentID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"site_id": in.SiteID, "deployment": deploymentDTO(found)}, nil
	})

	addTool(s, server, principal, security.ScopeSitesRead, &mcp.Tool{
		Name:        "list_deployments",
		Description: "List deployments of a site, newest first, with a bounded page size.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, in listDeploymentsInput) (map[string]any, error) {
		limit := in.Limit
		if limit <= 0 {
			limit = 20
		}
		if limit > 100 {
			limit = 100
		}
		items, err := s.deps.Deployments.List(ctx, principal, in.SiteID, limit)
		if err != nil {
			return nil, err
		}
		out := make([]map[string]any, 0, len(items))
		for _, item := range items {
			out = append(out, deploymentDTO(item))
		}
		return map[string]any{"site_id": in.SiteID, "items": out, "limit": limit}, nil
	})

	addTool(s, server, principal, security.ScopeSitesWrite, &mcp.Tool{
		Name:        "publish_deployment",
		Description: "Activate a ready deployment atomically. Requires expected_active_deployment_id (empty for the first publish) so a concurrent change is not overwritten. Returns the public URL and the new active deployment id.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: boolPtr(false), IdempotentHint: true},
	}, func(ctx context.Context, in publishDeploymentInput) (map[string]any, error) {
		dep, activatedSite, err := s.deps.Deployments.Publish(ctx, principal, in.SiteID, in.DeploymentID,
			strings.TrimSpace(in.ExpectedActiveDeploymentID), requestIDFromContext(ctx),
			s.deployIdempotency(principal, "mcp.publish_deployment", map[string]any{
				"site_id": in.SiteID, "deployment_id": in.DeploymentID,
				"expected_active_deployment_id": in.ExpectedActiveDeploymentID,
				"idempotency_key":               in.IdempotencyKey,
			}))
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"site_id":    in.SiteID,
			"deployment": deploymentDTO(dep),
			"site":       s.siteDTO(ctx, activatedSite),
			"url":        s.siteURL(ctx, activatedSite),
			"hint":       "verify with a real HTTP GET of the URL before reporting success",
		}, nil
	})

	addTool(s, server, principal, security.ScopeSitesWrite, &mcp.Tool{
		Name:        "rollback_deployment",
		Description: "Reactivate a previous, intact release of the same site. Supply expected_active_deployment_id from get_site.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: boolPtr(true), IdempotentHint: true},
	}, func(ctx context.Context, in rollbackDeploymentInput) (map[string]any, error) {
		dep, activatedSite, err := s.deps.Deployments.Rollback(ctx, principal, in.SiteID, in.DeploymentID,
			strings.TrimSpace(in.ExpectedActiveDeploymentID), requestIDFromContext(ctx),
			s.deployIdempotency(principal, "mcp.rollback_deployment", map[string]any{
				"site_id": in.SiteID, "deployment_id": in.DeploymentID,
				"expected_active_deployment_id": in.ExpectedActiveDeploymentID,
				"idempotency_key":               in.IdempotencyKey,
			}))
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"site_id":    in.SiteID,
			"deployment": deploymentDTO(dep),
			"site":       s.siteDTO(ctx, activatedSite),
			"url":        s.siteURL(ctx, activatedSite),
		}, nil
	})
}

func validationReport(report bundle.Report) map[string]any {
	out := map[string]any{
		"valid":       report.Valid,
		"errors":      issuesDTO(report.Errors),
		"warnings":    issuesDTO(report.Warnings),
		"file_count":  report.FileCount,
		"total_bytes": report.TotalBytes,
	}
	if report.Manifest != nil {
		out["manifest"] = map[string]any{
			"name":           report.Manifest.Name,
			"public_dir":     report.Manifest.PublicDir,
			"schema_version": report.Manifest.SchemaVersion,
		}
	}
	return out
}

func issuesDTO(issues []model.ValidationIssue) []map[string]any {
	out := make([]map[string]any, 0, len(issues))
	for _, issue := range issues {
		item := map[string]any{"code": issue.Code, "message": issue.Message, "severity": issue.Severity}
		if issue.Path != "" {
			item["path"] = issue.Path
		}
		out = append(out, item)
		if len(out) == 32 {
			break
		}
	}
	return out
}

func timeOrEmpty(value *time.Time) string {
	if value == nil {
		return ""
	}
	return value.UTC().Format(time.RFC3339)
}

var _ = json.Marshal
var _ = site.ErrNotFound
