package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/juev/freshgo/internal/storetest"
)

func TestMigrationFeverKeyDigest(t *testing.T) {
	ctx := context.Background()
	const wireKey = "0123456789abcdef0123456789abcdef"
	digestBytes := sha256.Sum256([]byte(wireKey))
	digest := hex.EncodeToString(digestBytes[:])

	for _, e := range storetest.Engines() {
		t.Run(e.Name, func(t *testing.T) {
			driver, dsn := e.New(t)
			before, err := connect(driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = before.Close() })

			migrations, err := loadMigrations(driver)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := before.exec(ctx, "CREATE TABLE schema_migrations (version BIGINT PRIMARY KEY)"); err != nil {
				t.Fatal(err)
			}
			for _, m := range migrations[:20] {
				if _, err := before.q.ExecContext(ctx, m.sql); err != nil {
					t.Fatalf("apply v%d fixture migration: %v", m.version, err)
				}
				if _, err := before.exec(ctx, "INSERT INTO schema_migrations (version) VALUES (?)", m.version); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := before.exec(ctx, `INSERT INTO users (name, api_password_hash, fever_key, settings) VALUES ('alice', '', ?, '{}')`, wireKey); err != nil {
				t.Fatalf("insert v20 user: %v", err)
			}
			if _, err := before.exec(ctx, `INSERT INTO users (name, api_password_hash, fever_key, settings) VALUES ('empty', '', '', '{}')`); err != nil {
				t.Fatalf("insert empty v20 user: %v", err)
			}
			if err := before.Close(); err != nil {
				t.Fatal(err)
			}

			s, err := Open(ctx, driver, dsn)
			if err != nil {
				t.Fatalf("upgrade v20 database: %v", err)
			}
			t.Cleanup(func() { _ = s.Close() })
			if version, latest, err := s.SchemaVersion(ctx); err != nil || version != latest {
				t.Fatalf("schema version = %d, %v; want %d", version, err, latest)
			}
			var stored string
			if err := s.queryRow(ctx, `SELECT fever_key FROM users WHERE name = 'alice'`).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if stored != digest {
				t.Errorf("stored key = %q, want SHA-256 digest %q", stored, digest)
			}
			user, err := s.UserByFeverKey(ctx, wireKey)
			if err != nil || user.Name != "alice" {
				t.Errorf("lookup with wire key = %+v, %v; want alice", user, err)
			} else if user.FeverKeyDigest != digest {
				t.Errorf("lookup returned digest %q, want %q", user.FeverKeyDigest, digest)
			}
			if _, err := s.UserByFeverKey(ctx, digest); !errors.Is(err, ErrNotFound) {
				t.Errorf("lookup with stored digest = %v; want ErrNotFound", err)
			}
			var empty string
			if err := s.queryRow(ctx, `SELECT fever_key FROM users WHERE name = 'empty'`).Scan(&empty); err != nil {
				t.Fatal(err)
			}
			if empty != "" {
				t.Errorf("empty key migrated to %q", empty)
			}
			if _, err := s.exec(ctx, `UPDATE users SET fever_key = ? WHERE name = 'empty'`, wireKey); err == nil {
				t.Error("database accepted 32-character raw key; want length constraint violation")
			}

			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(ctx, driver, dsn)
			if err != nil {
				t.Fatalf("reopen upgraded database: %v", err)
			}
			t.Cleanup(func() { _ = reopened.Close() })
			if err := reopened.queryRow(ctx, `SELECT fever_key FROM users WHERE name = 'alice'`).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if stored != digest {
				t.Errorf("stored key after reopen = %q, want %q", stored, digest)
			}
		})
	}
}
