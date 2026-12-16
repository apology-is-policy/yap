package sqlstore

import (
	"context"
	"errors"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Postgres is the dialect of Postgres at dsn, for any number of processes.
// Events travel through NOTIFY, and a connection of its own that LISTENs.
func Postgres(dsn string) Dialect {
	return Dialect{
		Name:             "postgres",
		Placeholder:      func(n int) string { return "$" + strconv.Itoa(n) },
		Key:              "TEXT",
		Text:             "TEXT",
		Int:              "BIGINT",
		DDLInTransaction: true,
		Retryable: func(err error) bool {
			var e *pgconn.PgError
			// serialization_failure, deadlock_detected and unique_violation
			return errors.As(err, &e) && (e.Code == "40001" || e.Code == "40P01" || e.Code == "23505")
		},
		Notify: "SELECT pg_notify('yap', ?)",
		Listen: func(ctx context.Context, ready func(), deliver func(string)) error {
			conn, err := pgx.Connect(ctx, dsn)
			if err != nil {
				return err
			}
			defer conn.Close(context.Background())
			if _, err := conn.Exec(ctx, "LISTEN yap"); err != nil {
				return err
			}
			ready()
			for {
				nf, err := conn.WaitForNotification(ctx)
				if err != nil {
					return err
				}
				deliver(nf.Payload)
			}
		},
	}
}
