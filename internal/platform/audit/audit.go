// Package audit records management operations. Events never contain payloads,
// PII or secrets (FR-009).
package audit

import (
	"time"

	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/security"
)

// Actions are stable audit action names.
const (
	ActionBootstrap     = "bootstrap"
	ActionAccountCreate = "account.create"
	ActionTokenCreate   = "token.create"
	ActionTokenRevoke   = "token.revoke"
	ActionSiteCreate    = "site.create"
	ActionSiteUpdate    = "site.update"
	ActionSiteRead      = "site.read"

	ActionDeploymentPrepare  = "deployment.prepare"
	ActionDeploymentUpload   = "deployment.upload"
	ActionDeploymentValidate = "deployment.validate"
	ActionDeploymentPublish  = "deployment.publish"
	ActionDeploymentRollback = "deployment.rollback"
	ActionDeploymentPreview  = "deployment.preview"
	ActionDeploymentCleanup  = "deployment.cleanup"
)

// Event builds an audit event for an authenticated principal.
func Event(actor security.Principal, siteID, action, result, requestID, note string, now time.Time) model.AuditEvent {
	return model.AuditEvent{
		OccurredAt:       now.UTC(),
		ActorPrincipalID: actor.ID,
		ActorAccountID:   actor.AccountID,
		SiteID:           siteID,
		Action:           action,
		Result:           result,
		RequestID:        requestID,
		Note:             note,
	}
}

// OperatorEvent builds an audit event for the local offline CLI, which has no
// authenticated principal (ADR-0007).
func OperatorEvent(action, result, requestID, note string, now time.Time) model.AuditEvent {
	return model.AuditEvent{
		OccurredAt: now.UTC(),
		Action:     action,
		Result:     result,
		RequestID:  requestID,
		Note:       note,
	}
}
