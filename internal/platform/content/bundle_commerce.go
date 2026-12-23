package content

import (
	"context"
	"errors"
	"fmt"

	"mcp-hosting/internal/platform/commerce"
	"mcp-hosting/internal/platform/schemacontract"
	"mcp-hosting/internal/platform/sitedb"
)

// ErrCommerceUnavailable means the active release has no Commerce declaration.
var ErrCommerceUnavailable = errors.New("content: commerce is not active")

// ErrCommerceInvalid marks a declaration rejected by the Commerce contract.
var ErrCommerceInvalid = errors.New("content: commerce declaration is invalid")

// CheckBundleCommerce validates a Commerce declaration against the effective
// schema plus any schema the same bundle introduces. It writes nothing.
func (s *Service) CheckBundleCommerce(ctx context.Context, siteID string, desiredSchema, desiredCommerce []byte) error {
	definition, problems := commerce.Parse(desiredCommerce)
	if len(problems) > 0 {
		return commerceProblems(problems)
	}
	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return err
	}
	defer handle.Release()
	current, err := sitedb.LoadRevision(ctx, handle.DB)
	if err != nil {
		return err
	}
	collections := current.Schema.Collections
	if len(desiredSchema) > 0 {
		desired, problems := schemacontract.Parse(desiredSchema)
		if len(problems) > 0 {
			return problems
		}
		collections = mergeCollections(collections, desired.Collections)
	}
	if problems := commerce.ValidateAgainstSchema(definition, collections); len(problems) > 0 {
		return commerceProblems(problems)
	}
	return nil
}

// StoreReleaseCommerce validates and stores the declaration of one immutable
// release. The active pointer is switched only after this succeeds.
func (s *Service) StoreReleaseCommerce(ctx context.Context, siteID, deploymentID string, payload []byte) error {
	definition, problems := commerce.Parse(payload)
	if len(problems) > 0 {
		return commerceProblems(problems)
	}
	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return err
	}
	defer handle.Release()
	handle.WriteMu.Lock()
	defer handle.WriteMu.Unlock()
	current, err := sitedb.LoadRevision(ctx, handle.DB)
	if err != nil {
		return err
	}
	if problems := commerce.ValidateAgainstSchema(definition, current.Schema.Collections); len(problems) > 0 {
		return commerceProblems(problems)
	}
	tx, err := handle.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := sitedb.SetReleaseCommerce(ctx, tx, deploymentID, payload, s.now().UTC()); err != nil {
		return err
	}
	return tx.Commit()
}

// Commerce returns the declaration of the active release. activeDeploymentID
// comes from the platform's site record, not from a request.
func (s *Service) Commerce(ctx context.Context, siteID, activeDeploymentID string) (commerce.Definition, string, error) {
	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return commerce.Definition{}, "", err
	}
	defer handle.Release()
	state, err := sitedb.LoadCommerceForActive(ctx, handle.DB, activeDeploymentID)
	if errors.Is(err, sitedb.ErrNoCommerce) {
		return commerce.Definition{}, "", ErrCommerceUnavailable
	}
	if err != nil {
		return commerce.Definition{}, "", err
	}
	definition, problems := commerce.Parse(state.Payload)
	if len(problems) > 0 {
		return commerce.Definition{}, "", fmt.Errorf("content: stored commerce is invalid: %w", problems[0])
	}
	return definition, state.DeploymentID, nil
}

func commerceProblems(problems []commerce.Problem) error {
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrCommerceInvalid, problems[0].Error())
}
