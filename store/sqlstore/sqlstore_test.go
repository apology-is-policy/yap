package sqlstore_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/apology-is-policy/yap/store"
	"github.com/apology-is-policy/yap/store/sqlstore"
	"github.com/apology-is-policy/yap/store/storetest"
)

func TestSQLite(t *testing.T) {
	storetest.Run(t, storetest.Factory{
		New: func(t *testing.T) store.Store {
			s, err := sqlstore.Open(t.Context(), "sqlite:"+filepath.Join(t.TempDir(), "yap.db"), nil)
			if err != nil {
				t.Fatal(err)
			}
			return s
		},
	})
}

func TestSQLiteReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "yap.db")
	s, err := sqlstore.Open(t.Context(), "sqlite:"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRoom(t.Context(), store.Conversation{Name: "kept"}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = sqlstore.Open(t.Context(), "sqlite:"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.RoomByName(t.Context(), "kept"); err != nil {
		t.Fatalf("after reopening: %v", err)
	}
}

func TestBadDSN(t *testing.T) {
	for _, dsn := range []string{"", "mysql://x", "sqlite:", "sqlite:x.db?mode=ro"} {
		if s, err := sqlstore.Open(t.Context(), dsn, nil); err == nil {
			s.Close()
			t.Errorf("Open(%q) succeeded", dsn)
		}
	}
}

// TestPostgres runs the suite against the server named by YAP_TEST_POSTGRES,
// for example postgres://postgres:yap@localhost:5432/postgres. Every test
// gets a database of its own, which needs the CREATEDB privilege.
func TestPostgres(t *testing.T) {
	base := os.Getenv("YAP_TEST_POSTGRES")
	if base == "" {
		t.Skip("YAP_TEST_POSTGRES is not set")
	}
	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	fresh := func(t *testing.T) string {
		b := make([]byte, 6)
		rand.Read(b)
		name := "yap_test_" + hex.EncodeToString(b)
		if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+name); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			admin.ExecContext(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		})
		u, err := url.Parse(base)
		if err != nil {
			t.Fatal(err)
		}
		u.Path = "/" + name
		return u.String()
	}
	dsns := map[store.Store]string{}
	open := func(t *testing.T, dsn string) store.Store {
		s, err := sqlstore.Open(t.Context(), dsn, nil)
		if err != nil {
			t.Fatal(err)
		}
		dsns[s] = dsn
		return s
	}
	storetest.Run(t, storetest.Factory{
		New:     func(t *testing.T) store.Store { return open(t, fresh(t)) },
		Replica: func(t *testing.T, s store.Store) store.Store { return open(t, dsns[s]) },
	})
}
