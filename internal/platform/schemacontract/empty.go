package schemacontract

// EmptySchema returns a valid schema without collections (initial revision).
func EmptySchema() *Schema {
	return &Schema{SchemaVersion: SchemaVersion, Collections: []Collection{}}
}
