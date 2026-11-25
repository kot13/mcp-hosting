package schemacontract

import (
	"encoding/json"
	"fmt"
	"math/big"
	"sort"
	"strings"
)

type bigRat = big.Rat

// ChangeKind enumerates diff entries.
const (
	ChangeAddCollection = "collection_added"
	ChangeAddField      = "field_added"
	ChangeAddIndex      = "index_added"
	ChangeRelax         = "constraint_relaxed"
	ChangeRemove        = "collection_removed"
	ChangeRemoveField   = "field_removed"
	ChangeTypeChange    = "field_type_changed"
	ChangeTighten       = "constraint_tightened"
	ChangeAccess        = "access_changed"
	ChangeRelation      = "relation_changed"
)

// Change is one difference between effective and desired schema.
type Change struct {
	Kind        string `json:"kind"`
	Collection  string `json:"collection"`
	Field       string `json:"field,omitempty"`
	Detail      string `json:"detail,omitempty"`
	Destructive bool   `json:"destructive,omitempty"`
}

// Diff is the full comparison result.
type Diff struct {
	Changes       []Change `json:"changes"`
	Destructive   []Change `json:"destructive"`
	AccessChanges []Change `json:"access_changes,omitempty"`
}

// Empty reports whether the schemas are equivalent.
func (d Diff) Empty() bool { return len(d.Changes) == 0 }

// Additive reports whether all changes can be applied without data loss and
// without silently changing public access (ADR-0021 §3).
func (d Diff) Additive() bool { return len(d.Destructive) == 0 && len(d.AccessChanges) == 0 }

// DiffSchemas compares effective (current) with desired (from a bundle or plan).
func DiffSchemas(current, desired *Schema) Diff {
	var diff Diff
	currentByName := make(map[string]*Collection, len(current.Collections))
	for index := range current.Collections {
		currentByName[current.Collections[index].Name] = &current.Collections[index]
	}
	desiredByName := make(map[string]*Collection, len(desired.Collections))
	for index := range desired.Collections {
		desiredByName[desired.Collections[index].Name] = &desired.Collections[index]
	}

	desiredNames := make([]string, 0, len(desiredByName))
	for name := range desiredByName {
		desiredNames = append(desiredNames, name)
	}
	sort.Strings(desiredNames)

	for _, name := range desiredNames {
		target := desiredByName[name]
		base, exists := currentByName[name]
		if !exists {
			diff.Changes = append(diff.Changes, Change{Kind: ChangeAddCollection, Collection: name})
			continue
		}
		diff.Changes = append(diff.Changes, diffCollection(base, target)...)
	}

	currentNames := make([]string, 0, len(currentByName))
	for name := range currentByName {
		currentNames = append(currentNames, name)
	}
	sort.Strings(currentNames)
	for _, name := range currentNames {
		if _, ok := desiredByName[name]; ok {
			continue
		}
		diff.Changes = append(diff.Changes, Change{
			Kind: ChangeRemove, Collection: name, Destructive: true,
			Detail: "removing a collection would destroy its records",
		})
	}

	for _, change := range diff.Changes {
		switch {
		case change.Destructive:
			diff.Destructive = append(diff.Destructive, change)
		case change.Kind == ChangeAccess:
			diff.AccessChanges = append(diff.AccessChanges, change)
		}
	}
	return diff
}

func diffCollection(current, desired *Collection) []Change {
	var changes []Change
	fieldNames := make([]string, 0, len(desired.Fields))
	for name := range desired.Fields {
		fieldNames = append(fieldNames, name)
	}
	sort.Strings(fieldNames)

	for _, name := range fieldNames {
		target := desired.Fields[name]
		base, exists := current.Fields[name]
		if !exists {
			change := Change{Kind: ChangeAddField, Collection: current.Name, Field: name}
			if target.Required && len(target.Default) == 0 {
				change.Destructive = true
				change.Detail = "new required field without a default cannot be added to existing records"
			}
			changes = append(changes, change)
			if target.Index || target.Unique {
				changes = append(changes, Change{Kind: ChangeAddIndex, Collection: current.Name, Field: name})
			}
			continue
		}
		if base.Type != target.Type {
			changes = append(changes, Change{
				Kind: ChangeTypeChange, Collection: current.Name, Field: name, Destructive: true,
				Detail: fmt.Sprintf("changing %s to %s requires data conversion", base.Type, target.Type),
			})
			continue
		}
		if base.Relation != target.Relation {
			changes = append(changes, Change{
				Kind: ChangeRelation, Collection: current.Name, Field: name, Destructive: true,
				Detail: "changing a relation target would orphan existing references",
			})
			continue
		}
		if tightened(base, target) {
			changes = append(changes, Change{
				Kind: ChangeTighten, Collection: current.Name, Field: name, Destructive: true,
				Detail: "tightening a constraint may invalidate existing records",
			})
		} else if relaxed(base, target) {
			changes = append(changes, Change{Kind: ChangeRelax, Collection: current.Name, Field: name})
		}
		if !base.Unique && target.Unique {
			changes = append(changes, Change{Kind: ChangeAddIndex, Collection: current.Name, Field: name})
		}
		if !base.Index && target.Index {
			changes = append(changes, Change{Kind: ChangeAddIndex, Collection: current.Name, Field: name})
		}
		if defaultChanged(base.Default, target.Default) {
			changes = append(changes, Change{Kind: ChangeTighten, Collection: current.Name, Field: name, Destructive: true,
				Detail: "changing a default does not rewrite existing rows and is rejected to keep the schema predictable"})
		}
	}

	currentFieldNames := make([]string, 0, len(current.Fields))
	for name := range current.Fields {
		currentFieldNames = append(currentFieldNames, name)
	}
	sort.Strings(currentFieldNames)
	for _, name := range currentFieldNames {
		if _, ok := desired.Fields[name]; !ok {
			changes = append(changes, Change{
				Kind: ChangeRemoveField, Collection: current.Name, Field: name, Destructive: true,
				Detail: "removing a field would destroy its data",
			})
		}
	}

	if accessSignature(current.Access) != accessSignature(desired.Access) {
		changes = append(changes, Change{
			Kind: ChangeAccess, Collection: current.Name,
			Detail: "public access must be changed explicitly, not through a schema migration",
		})
	}
	return changes
}

func tightened(base, target Field) bool {
	if !base.Required && target.Required {
		return true
	}
	if lengthLimit(base) > lengthLimit(target) {
		return true
	}
	if base.Max != nil && (target.Max == nil || compareNumbers(base.Max, target.Max) < 0) {
		return true
	}
	if base.Min != nil && (target.Min == nil || compareNumbers(base.Min, target.Min) > 0) {
		return true
	}
	if base.Scale != nil && target.Scale != nil && *base.Scale != *target.Scale {
		return true
	}
	return false
}

func relaxed(base, target Field) bool {
	if base.Required && !target.Required {
		return true
	}
	if lengthLimit(base) < lengthLimit(target) {
		return true
	}
	if lengthLimit(base) < lengthLimit(target) {
		return true
	}
	if base.Max != nil && target.Max != nil && compareNumbers(base.Max, target.Max) > 0 {
		return true
	}
	if base.Min != nil && target.Min != nil && compareNumbers(base.Min, target.Min) < 0 {
		return true
	}
	return false
}

func lengthLimit(field Field) int {
	if field.MaxLength != nil {
		return *field.MaxLength
	}
	switch field.Type {
	case TypeText:
		return DefaultTextMaxLength
	default:
		return DefaultStringMaxLength
	}
}

func compareNumbers(left, right *json.Number) int {
	leftValue, leftOK := new(bigRat).SetString(left.String())
	rightValue, rightOK := new(bigRat).SetString(right.String())
	if !leftOK || !rightOK {
		return 0
	}
	return leftValue.Cmp(rightValue)
}

func defaultChanged(left, right json.RawMessage) bool {
	if len(left) == 0 && len(right) == 0 {
		return false
	}
	return string(left) != string(right)
}

// accessSignature renders the public access configuration for comparison.
func accessSignature(access Access) string {
	read := access.PublicRead
	if read == nil {
		return "private"
	}
	whereKeys := make([]string, 0, len(read.Where))
	for key := range read.Where {
		whereKeys = append(whereKeys, key)
	}
	sort.Strings(whereKeys)
	var builder strings.Builder
	builder.WriteString("read|")
	builder.WriteString(strings.Join(read.Fields, ","))
	builder.WriteString("|")
	for _, key := range whereKeys {
		encoded, _ := json.Marshal(read.Where[key])
		builder.WriteString(key + "=" + string(encoded) + ";")
	}
	builder.WriteString("|f:")
	builder.WriteString(strings.Join(read.Filterable, ","))
	builder.WriteString("|s:")
	builder.WriteString(strings.Join(read.Sortable, ","))
	builder.WriteString("|c:")
	builder.WriteString(strings.Join(read.CORSOrigins, ","))
	return builder.String()
}

// AccessChange describes an explicit public-policy update.
type AccessChange struct {
	Collection string      `json:"collection"`
	Before     *PublicRead `json:"before"`
	After      *PublicRead `json:"after"`
}

// ApplyAccess replaces the public_read policy of one collection in the schema.
// It returns a copy; the caller persists it as a new revision with source
// "access" (ADR-0018 §4).
func ApplyAccess(schema *Schema, collection string, read *PublicRead) (*Schema, *Error) {
	updated := schema.Clone()
	for index := range updated.Collections {
		if updated.Collections[index].Name != collection {
			continue
		}
		updated.Collections[index].Access.PublicRead = read
		if problems := updated.Collections[index].Access.Validate(&updated.Collections[index]); len(problems) > 0 {
			return nil, &problems[0]
		}
		return updated, nil
	}
	return nil, &Error{Code: "unknown_collection", Message: "collection " + collection + " does not exist"}
}

// Validate checks only the access section of a collection.
func (a Access) Validate(collection *Collection) ErrorList {
	clone := Schema{SchemaVersion: SchemaVersion, Collections: []Collection{*collection}}
	return validateAccess("access", clone.Collections[0], &clone)
}

// ApplyAdditive produces the new effective schema after a plan is approved.
// Every change must be additive; otherwise an error is returned.
func ApplyAdditive(current, desired *Schema) (*Schema, ErrorList) {
	diff := DiffSchemas(current, desired)
	if !diff.Additive() {
		var problems ErrorList
		for _, change := range diff.Destructive {
			problems = append(problems, Error{
				Code:    "destructive_change",
				Path:    change.Collection + "." + change.Field,
				Message: change.Detail,
			})
		}
		return nil, problems
	}
	return desired.Clone(), nil
}
