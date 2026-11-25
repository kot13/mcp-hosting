package mcpapi

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mcp-hosting/internal/security"
)

type getBackupInput struct {
	BackupID string `json:"backup_id,omitempty" jsonschema:"snapshot id; omit to list recent snapshots"`
}

type exportInput struct {
	SiteID string `json:"site_id" jsonschema:"site identifier"`
	Output string `json:"output,omitempty" jsonschema:"optional absolute output path"`
}

func (s *Service) registerBackupTools(server *mcp.Server, principal security.Principal) {
	addTool(s, server, principal, security.ScopeAdmin, &mcp.Tool{
		Name:        "create_backup",
		Description: "Create a consistent installation snapshot (platform database, every site database, media and served releases) with a checksummed manifest. External copies are encrypted and verified when configured.",
	}, func(ctx context.Context, in struct{}) (map[string]any, error) {
		record, err := s.deps.Backup.Create(ctx)
		if err != nil {
			return nil, err
		}
		return map[string]any{"backup": record}, nil
	})

	addTool(s, server, principal, security.ScopeAdmin, &mcp.Tool{
		Name:        "get_backup",
		Description: "Read one snapshot metadata record, or list recent snapshots when backup_id is empty.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, in getBackupInput) (map[string]any, error) {
		if in.BackupID == "" {
			records, err := s.deps.Backup.List(ctx, 50)
			if err != nil {
				return nil, err
			}
			return map[string]any{"items": records}, nil
		}
		record, err := s.deps.Backup.Get(ctx, in.BackupID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"backup": record}, nil
	})

	addTool(s, server, principal, security.ScopeSitesRead, &mcp.Tool{
		Name:        "prepare_export",
		Description: "Build a portable site archive: site database, media, served releases, records.json and a checksum manifest. Never includes credentials or other tenants.",
	}, func(ctx context.Context, in exportInput) (map[string]any, error) {
		if _, err := s.authorizeSite(ctx, principal, in.SiteID); err != nil {
			return nil, err
		}
		record, err := s.deps.Backup.ExportSite(ctx, in.SiteID, in.Output)
		if err != nil {
			return nil, err
		}
		return map[string]any{"export": record}, nil
	})
}
