package px

import (
	"errors"
	"testing"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/n-r-w/testdock/v2"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// TestSendBatchRunsCallbacks verifies mixed commands and the affected-row count.
func TestSendBatchRunsCallbacks(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Arrange a batch with a plain write and all three pgx callback types.
	pool, _ := testdock.GetPgxPool(t, testdock.DefaultPostgresDSN)
	_, err := pool.Exec(ctx, "CREATE TABLE items (id integer PRIMARY KEY, value integer NOT NULL)")
	require.NoError(t, err)

	batch := new(pgx.Batch)
	var firstValue int
	batch.Queue("SELECT 7").QueryRow(func(row pgx.Row) error {
		return row.Scan(&firstValue)
	})
	batch.Queue("INSERT INTO items (id, value) VALUES (1, 10), (2, 20)")
	var updated int64
	batch.Queue("UPDATE items SET value = value + 1").Exec(func(tag pgconn.CommandTag) error {
		updated = tag.RowsAffected()
		return nil
	})
	var values []int
	batch.Queue("SELECT value FROM items ORDER BY id").Query(func(rows pgx.Rows) error {
		var scanErr error
		values, scanErr = pgx.CollectRows(rows, pgx.RowTo[int])
		return scanErr
	})

	// Act by running the complete batch.
	affected, err := SendBatch(ctx, pool, batch)

	// Assert that all callbacks ran and only the plain write contributed to the count.
	require.NoError(t, err)
	require.Equal(t, 7, firstValue)
	require.EqualValues(t, 2, updated)
	require.Equal(t, []int{11, 21}, values)
	require.EqualValues(t, 2, affected)
}

// TestSendBatchReturnsCallbackError verifies that later callbacks do not run after an error.
func TestSendBatchReturnsCallbackError(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Arrange a callback that fails before the last command's callback.
	pool, _ := testdock.GetPgxPool(t, testdock.DefaultPostgresDSN)
	batch := new(pgx.Batch)
	batch.Queue("SELECT 1")
	callbackErr := errors.New("reject result")
	batch.Queue("SELECT 2").QueryRow(func(row pgx.Row) error {
		var value int
		if err := row.Scan(&value); err != nil {
			return err
		}
		return callbackErr
	})
	var lastCalled bool
	batch.Queue("SELECT 3").Exec(func(pgconn.CommandTag) error {
		lastCalled = true
		return nil
	})

	// Act by running the batch with the failing callback.
	affected, err := SendBatch(ctx, pool, batch)

	// Assert that the first error is returned without a partial count or a later callback.
	require.ErrorIs(t, err, callbackErr)
	require.Zero(t, affected)
	require.False(t, lastCalled)
}

// TestBatchHelpersReturnCommitError verifies errors that PostgreSQL reports only when closing the batch.
func TestBatchHelpersReturnCommitError(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Arrange a foreign key that is checked at commit, not by INSERT.
	pool, _ := testdock.GetPgxPool(t, testdock.DefaultPostgresDSN)
	_, err := pool.Exec(ctx, "CREATE TABLE parent (id integer PRIMARY KEY)")
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `CREATE TABLE child (
		id integer REFERENCES parent(id) DEFERRABLE INITIALLY DEFERRED
	)`)
	require.NoError(t, err)

	t.Run("write", func(t *testing.T) {
		// Arrange an INSERT whose foreign key will fail.
		batch := new(pgx.Batch)
		batch.Queue("INSERT INTO child (id) VALUES (1)")

		// Act by running the batch without an explicit transaction.
		affected, err := SendBatch(t.Context(), pool, batch)

		// Assert that the commit error is returned, not the number of rolled-back rows.
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, pgerrcode.ForeignKeyViolation, pgErr.Code)
		require.Zero(t, affected)
	})

	t.Run("query", func(t *testing.T) {
		// Arrange an INSERT that returns a row before its foreign key is checked.
		batch := new(pgx.Batch)
		batch.Queue("INSERT INTO child (id) VALUES (2) RETURNING id")
		var ids []int

		// Act by scanning its result and waiting for the batch to finish.
		err := SendBatchQuery(t.Context(), pool, batch, &ids)

		// Assert that the commit error is returned even after reading the result.
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, pgerrcode.ForeignKeyViolation, pgErr.Code)
	})

	// Assert that neither batch committed a row.
	var count int64
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM child").Scan(&count))
	require.Zero(t, count)
}

// TestSendBatchQueryPreservesQueryError verifies that a close error does not replace a query error.
func TestSendBatchQueryPreservesQueryError(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Arrange failures from both reading and closing the batch.
	ctrl := gomock.NewController(t)
	batch := new(pgx.Batch)
	batch.Queue("SELECT 1")
	batcher := NewMockIBatcher(ctrl)
	result := NewMockBatchResults(ctrl)
	queryErr := errors.New("query failed")
	closeErr := errors.New("close failed")
	gomock.InOrder(
		batcher.EXPECT().SendBatch(ctx, batch).Return(result),
		result.EXPECT().Query().Return(nil, queryErr),
		result.EXPECT().Close().Return(closeErr),
	)
	var values []int

	// Act by reading the batch.
	err := SendBatchQuery(ctx, batcher, batch, &values)

	// Assert that the caller gets the query error.
	require.ErrorIs(t, err, queryErr)
	require.Empty(t, values)
}
