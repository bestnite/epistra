package app

import (
	"testing"

	"mail/internal/store"
)

func TestSetupSchemaProblemMatchesActivationRule(t *testing.T) {
	cases := []struct {
		name string
		insp dbInspection
		want string
	}{
		{"fresh", dbInspection{}, ""},
		{"zero-row retry", dbInspection{HasAppTable: true, DataRows: 0, SchemaVersion: store.SchemaVersion, Tables: []string{"messages", "schema_migrations"}}, ""},
		{"populated app", dbInspection{HasAppTable: true, DataRows: 1, SchemaVersion: store.SchemaVersion}, msgAlreadyInitialized},
		{"foreign table", dbInspection{HasAppTable: true, HasNonAppTable: true}, msgDatabaseNotEmpty},
		{"schema too new", dbInspection{HasAppTable: true, SchemaVersion: store.SchemaVersion + 1}, msgSchemaIncompatible},
		{"foreign only", dbInspection{Tables: []string{"foreign"}}, msgDatabaseNotEmpty},
	}
	for _, tc := range cases {
		if got := setupSchemaProblem(tc.insp); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
}
