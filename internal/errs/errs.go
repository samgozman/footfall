// Package errs keeps deferred cleanup errors from being dropped.
package errs

import (
	"context"
	"errors"
	"io"

	"github.com/jackc/pgx/v5"
)

// Close closes c and joins its error into *err.
func Close(err *error, c io.Closer) {
	if cerr := c.Close(); cerr != nil {
		*err = errors.Join(*err, cerr)
	}
}

// Rollback rolls tx back unless it was committed, joining any real failure into *err.
func Rollback(ctx context.Context, err *error, tx pgx.Tx) {
	rerr := tx.Rollback(context.WithoutCancel(ctx))
	if rerr != nil && !errors.Is(rerr, pgx.ErrTxClosed) {
		*err = errors.Join(*err, rerr)
	}
}
