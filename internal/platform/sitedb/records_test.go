package sitedb

import (
	"encoding/json"
	"errors"
	"testing"

	"mcp-hosting/internal/platform/schemacontract"
)

func TestWhereCoercesNumbersWithoutRounding(t *testing.T) {
	scale := 9
	integer := schemacontract.Field{Type: schemacontract.TypeInteger}
	decimal := schemacontract.Field{Type: schemacontract.TypeDecimal, Scale: &scale}
	for _, test := range []struct {
		value string
		field schemacontract.Field
		want  any
	}{
		{value: "9007199254740993", field: integer, want: int64(9007199254740993)},
		{value: "1.0", field: integer, want: int64(1)},
		{value: "1e-7", field: decimal, want: "0.000000100"},
		{value: "1.5", field: integer},
		{value: "0.0000001005", field: decimal},
	} {
		t.Run(test.value, func(t *testing.T) {
			got, err := coerceWhereValue(test.field, json.RawMessage(test.value))
			if test.want == nil {
				if !errors.Is(err, ErrInvalidPredicate) {
					t.Fatalf("error = %v, want ErrInvalidPredicate", err)
				}
				return
			}
			if err != nil || got != test.want {
				t.Fatalf("got (%v, %v), want (%v, nil)", got, err, test.want)
			}
		})
	}
}
