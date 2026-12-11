package store

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestUnavailable(t *testing.T) {
	cases := map[error]bool{
		nil:                                    false,
		errors.New("boom"):                     false,
		&pgconn.PgError{Code: "23505"}:         false, // unique violation: a real error
		&pgconn.PgError{Code: "57P01"}:         true,  // admin shutdown
		&pgconn.PgError{Code: "57P03"}:         true,  // cannot connect now
		&pgconn.PgError{Code: "08006"}:         true,  // connection failure
		fmt.Errorf("wrapped: %w", ErrNotFound): false,
		errors.New("conn closed"):              true,
	}
	for err, want := range cases {
		if got := Unavailable(err); got != want {
			t.Errorf("Unavailable(%v) = %v, want %v", err, got, want)
		}
	}
}
