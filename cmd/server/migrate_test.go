package main

import "testing"

func TestMigrateURLPicksTheEngineDriver(t *testing.T) {
	for _, tc := range []struct{ in, engine, want string }{
		{"postgresql://u:p%40ss@crdb:26257/aicontrolplane?sslmode=require", engineCockroach,
			"cockroachdb://u:p%40ss@crdb:26257/aicontrolplane?sslmode=require"},
		{"cockroachdb://u@crdb:26257/aicontrolplane-staging", engineCockroach,
			"cockroachdb://u@crdb:26257/aicontrolplane-staging"},
		{"postgres://aicp:hex@postgres:5432/aicp?sslmode=disable", enginePostgres,
			"postgres://aicp:hex@postgres:5432/aicp?sslmode=disable"},
		{"postgresql://aicp@postgres:5432/aicp", enginePostgres,
			"postgres://aicp@postgres:5432/aicp"},
	} {
		got, err := migrateURL(tc.in, tc.engine)
		if err != nil || got != tc.want {
			t.Errorf("migrateURL(%q, %s) = %q, %v; want %q", tc.in, tc.engine, got, err, tc.want)
		}
	}
	if _, err := migrateURL("mysql://u@h/db", enginePostgres); err == nil {
		t.Error("mysql:// accepted; want an error")
	}
}

func TestEngineOfVersionString(t *testing.T) {
	for v, want := range map[string]string{
		"CockroachDB CCL v25.4.4 (aarch64-unknown-linux-gnu, built 2025/12/01)":                  engineCockroach,
		"PostgreSQL 16.15 on aarch64-unknown-linux-musl, compiled by gcc (Alpine 14.2.0) 14.2.0": enginePostgres,
	} {
		if got := engineOf(v); got != want {
			t.Errorf("engineOf(%q) = %s, want %s", v, got, want)
		}
	}
}

func TestCockroachSchemeSkipsDetection(t *testing.T) {
	// No server at this address: a cockroachdb:// URL must not need one.
	if e, err := detectEngine("cockroachdb://u@127.0.0.1:1/x"); err != nil || e != engineCockroach {
		t.Errorf("got %q, %v", e, err)
	}
}

func TestDatabaseNameHidesCredentials(t *testing.T) {
	if got := databaseName("cockroachdb://u:secret@crdb:26257/aicontrolplane-staging?sslmode=require"); got != "aicontrolplane-staging" {
		t.Errorf("got %q", got)
	}
}
