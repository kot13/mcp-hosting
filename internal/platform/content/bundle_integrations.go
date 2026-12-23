package content

import (
	"context"
	"errors"
	"fmt"

	"mcp-hosting/internal/platform/integrations"
	"mcp-hosting/internal/platform/sitedb"
)

// ErrIntegrationsUnavailable means the active release has no integrations
// declaration.
var ErrIntegrationsUnavailable = errors.New("content: integrations are not active")

// ErrIntegrationsInvalid marks a declaration rejected by the integrations
// contract.
var ErrIntegrationsInvalid = errors.New("content: integrations declaration is invalid")

func (s *Service) LockDeliveryChange(ctx context.Context, siteID string) (func(), error) {
	return s.manager.LockDeliveryChange(ctx, siteID)
}

// CheckBundleIntegrations validates the integrations declaration without
// writing anything. The declaration is schema-independent.
func (s *Service) CheckBundleIntegrations(ctx context.Context, siteID string, desired []byte) error {
	if _, problems := integrations.Parse(desired); len(problems) > 0 {
		return integrationProblems(problems)
	}
	return nil
}

// StoreReleaseIntegrations records one immutable release's declaration.
func (s *Service) StoreReleaseIntegrations(ctx context.Context, siteID, deploymentID string, payload []byte) error {
	if _, problems := integrations.Parse(payload); len(problems) > 0 {
		return integrationProblems(problems)
	}
	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return err
	}
	defer handle.Release()
	handle.WriteMu.Lock()
	defer handle.WriteMu.Unlock()
	tx, err := handle.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := sitedb.SetReleaseIntegrations(ctx, tx, deploymentID, payload, s.now().UTC()); err != nil {
		return err
	}
	return tx.Commit()
}

// Integrations returns the active release's declaration. The active id comes
// from the platform site record, never from a request body.
func (s *Service) Integrations(ctx context.Context, siteID, activeDeploymentID string) (integrations.Declaration, string, error) {
	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return integrations.Declaration{}, "", err
	}
	defer handle.Release()
	state, err := sitedb.LoadReleaseIntegrations(ctx, handle.DB, activeDeploymentID)
	if errors.Is(err, sitedb.ErrNoIntegrations) {
		return integrations.Declaration{}, "", ErrIntegrationsUnavailable
	}
	if err != nil {
		return integrations.Declaration{}, "", err
	}
	definition, problems := integrations.Parse(state.Payload)
	if len(problems) > 0 {
		return integrations.Declaration{}, "", fmt.Errorf("content: stored integrations are invalid: %w", problems[0])
	}
	return definition, state.DeploymentID, nil
}

func integrationProblems(problems []integrations.Problem) error {
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrIntegrationsInvalid, problems[0].Error())
}
