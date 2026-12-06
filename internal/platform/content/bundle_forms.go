package content

import (
	"context"
	"errors"
	"fmt"

	"mcp-hosting/internal/platform/forms"
	"mcp-hosting/internal/platform/schemacontract"
	"mcp-hosting/internal/platform/sitedb"
)

// ErrFormsUnavailable means the active release has no forms declaration.
var ErrFormsUnavailable = errors.New("content: forms are not active")

// ErrFormsInvalid marks a declaration rejected by the form contract.
var ErrFormsInvalid = errors.New("content: forms declaration is invalid")

// CheckBundleForms validates a forms declaration against the effective schema
// plus the schema the same bundle introduces. It writes nothing.
func (s *Service) CheckBundleForms(ctx context.Context, siteID string, desiredSchema, desiredForms []byte) error {
	definition, problems := forms.Parse(desiredForms)
	if len(problems) > 0 {
		return formsProblems(problems)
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
	if problems := forms.ValidateAgainstSchema(definition, collections); len(problems) > 0 {
		return formsProblems(problems)
	}
	return nil
}

// StoreReleaseForms validates and stores the declaration for an immutable release.
func (s *Service) StoreReleaseForms(ctx context.Context, siteID, deploymentID string, payload []byte) error {
	definition, problems := forms.Parse(payload)
	if len(problems) > 0 {
		return formsProblems(problems)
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
	if problems := forms.ValidateAgainstSchema(definition, current.Schema.Collections); len(problems) > 0 {
		return formsProblems(problems)
	}
	tx, err := handle.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := sitedb.SetReleaseForms(ctx, tx, deploymentID, payload, s.now().UTC()); err != nil {
		return err
	}
	return tx.Commit()
}

// Forms returns the forms declaration of the ACTIVE release. activeDeploymentID
// is supplied by the caller, which owns the platform pointer: the site database
// holds only the per-release declarations.
func (s *Service) Forms(ctx context.Context, siteID, activeDeploymentID string) (forms.Definition, string, error) {
	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return forms.Definition{}, "", err
	}
	defer handle.Release()
	state, err := sitedb.LoadFormsForActive(ctx, handle.DB, activeDeploymentID)
	if errors.Is(err, sitedb.ErrNoForms) {
		return forms.Definition{}, "", ErrFormsUnavailable
	}
	if err != nil {
		return forms.Definition{}, "", err
	}
	definition, problems := forms.Parse(state.Payload)
	if len(problems) > 0 {
		return forms.Definition{}, "", fmt.Errorf("content: stored forms are invalid: %w", problems[0])
	}
	return definition, state.DeploymentID, nil
}

// CollectionForForm resolves the collection a form writes to.
func (s *Service) CollectionForForm(ctx context.Context, siteID string, form forms.Form) (*schemacontract.Collection, error) {
	handle, err := s.acquire(ctx, siteID)
	if err != nil {
		return nil, err
	}
	defer handle.Release()
	current, err := sitedb.LoadRevision(ctx, handle.DB)
	if err != nil {
		return nil, err
	}
	collection, ok := findCollection(current.Schema, form.Collection)
	if !ok {
		return nil, fmt.Errorf("%w: collection %s is not active", ErrNotFound, form.Collection)
	}
	return &collection, nil
}

func mergeCollections(current, desired []schemacontract.Collection) []schemacontract.Collection {
	byName := make(map[string]schemacontract.Collection, len(current)+len(desired))
	order := make([]string, 0, len(current)+len(desired))
	for _, collection := range current {
		if _, seen := byName[collection.Name]; !seen {
			order = append(order, collection.Name)
		}
		byName[collection.Name] = collection
	}
	for _, collection := range desired {
		if _, seen := byName[collection.Name]; !seen {
			order = append(order, collection.Name)
		}
		byName[collection.Name] = collection
	}
	merged := make([]schemacontract.Collection, 0, len(order))
	for _, name := range order {
		merged = append(merged, byName[name])
	}
	return merged
}

func formsProblems(problems []forms.Problem) error {
	if len(problems) == 0 {
		return nil
	}
	first := problems[0]
	return fmt.Errorf("%w: %s", ErrFormsInvalid, first.Error())
}

func findCollection(schema *schemacontract.Schema, name string) (schemacontract.Collection, bool) {
	for _, collection := range schema.Collections {
		if collection.Name == name {
			return collection, true
		}
	}
	return schemacontract.Collection{}, false
}
