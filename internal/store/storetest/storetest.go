// Package storetest gives tests a fresh Postgres database.
package storetest

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Comet0322/sandbox-service/internal/secret"
)

// DB makes a fresh database on the server SANDBOX_TEST_POSTGRES names and
// returns its URL, or skips the test when the variable is unset.
func DB(t *testing.T, prefix string) string {
	t.Helper()
	admin := os.Getenv("SANDBOX_TEST_POSTGRES")
	if admin == "" {
		t.Skip("SANDBOX_TEST_POSTGRES not set (a Postgres URL this test may create databases with)")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	name := prefix + "_" + strings.ToLower(secret.RandomID(6))
	// A statement cannot take the name as a parameter; the name is quoted as
	// an identifier, and no SQL string is built by concatenation.
	create := strings.Join([]string{"CREATE DATABASE", pgx.Identifier{name}.Sanitize()}, " ")
	if _, err := conn.Exec(ctx, create); err != nil {
		t.Fatal(err)
	}
	i := strings.LastIndex(admin, "/")
	q := ""
	if j := strings.Index(admin[i:], "?"); j >= 0 {
		q = admin[i+j:]
	}
	return admin[:i+1] + name + q
}
