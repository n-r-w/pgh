package px

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/georgysavva/scany/v2/pgxscan"
	pgx "github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/n-r-w/pgh/v2"
)

// ExecPlain executes a modification query. Querier can be either pgx.Tx or pg_types.Pool.
func ExecPlain(ctx context.Context, querier IQuerier, sql string, args pgh.Args) (pgconn.CommandTag, error) {
	var (
		tag pgconn.CommandTag
		err error
	)

	if tag, err = querier.Exec(ctx, sql, args...); err != nil {
		return tag, fmt.Errorf("sql exec: %w [%s]", err, pgh.TruncSQL(sql))
	}

	return tag, nil
}

// SelectPlain executes a query. Querier can be either pgx.Tx or pg_types.Pool.
func SelectPlain[T any](ctx context.Context, querier IQuerier, sql string, dst *[]T, args pgh.Args) error {
	if err := pgxscan.Select(ctx, querier, dst, sql, args...); err != nil {
		return fmt.Errorf("sql select: %w [%s]", err, pgh.TruncSQL(sql))
	}

	return nil
}

// SelectFuncPlain executes a query and passes each row to function f.
// Querier can be either pgx.Tx or pg_types.Pool.
func SelectFuncPlain(ctx context.Context, querier IQuerier, sql string, args pgh.Args,
	f func(pgx.Row) error,
) error {
	rows, err := querier.Query(ctx, sql, args...)
	if err != nil {
		return fmt.Errorf("sql select: %w [%s]", err, pgh.TruncSQL(sql))
	}
	defer rows.Close()

	for rows.Next() {
		if rowErr := f(rows); rowErr != nil {
			return rowErr
		}
	}

	if rowsErr := rows.Err(); rowsErr != nil {
		return fmt.Errorf("sql select: %w [%s]", rowsErr, pgh.TruncSQL(sql))
	}

	return nil
}

// SelectOnePlain executes a query. Querier can be either pgx.Tx or pg_types.Pool.
// dst must contain a variable, not a slice.
func SelectOnePlain[T any](ctx context.Context, querier IQuerier, sql string, dst *T, args pgh.Args) error {
	if err := pgxscan.Get(ctx, querier, dst, sql, args...); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// we don't need the original error, it contains extra service information that will come in the response
			return pgx.ErrNoRows
		}

		return fmt.Errorf("sql select: %w [%s]", err, pgh.TruncSQL(sql))
	}

	return nil
}

// ExecSplitPlain splits queries into groups of splitSize and executes them separately within a transaction.
// tx can be either pgx.Tx or pg_types.Pool.
func ExecSplitPlain(
	ctx context.Context,
	tx IBatcher,
	queries []string,
	args []pgh.Args,
	splitSize int,
) (rowsAffected int64, err error) {
	if splitSize <= 0 {
		return 0, errors.New("ExecSplitPlain: splitSize must be greater than zero")
	}

	var (
		l     = len(queries)
		idxTo int
		ra    int64
	)

	for idx := 0; idx < l; idx += splitSize {
		if idxTo = idx + splitSize; idxTo > l {
			idxTo = l
		}
		if ra, err = execSplitPlainHelper(ctx, tx, queries[idx:idxTo], args[idx:idxTo]); err != nil {
			return 0, err
		}
		rowsAffected += ra
	}
	return rowsAffected, nil
}

func execSplitPlainHelper(
	ctx context.Context,
	tx IBatcher,
	queries []string,
	args []pgh.Args,
) (rowsAffected int64, err error) {
	batch := pgx.Batch{}

	for idx, query := range queries {
		batch.Queue(query, args[idx]...)
	}

	return SendBatch(ctx, tx, &batch)
}

// InsertSplitPlain splits queries into groups of splitSize and executes them separately within a transaction.
// values - rows with the same number of values in each. tx can be either pgx.Tx or pg_types.Pool.
// Use this when COPY cannot be used, for example, when ON CONFLICT is required.
func InsertSplitPlain(
	ctx context.Context,
	tx IBatcher,
	sql string,
	values []pgh.Args,
	splitSize int,
) (rowsAffected int64, err error) {
	if splitSize <= 0 {
		return 0, errors.New("InsertSplitPlain: splitSize must be greater than zero")
	}

	var (
		l     = len(values)
		idxTo int
	)

	batch := pgx.Batch{}
	for idx := 0; idx < l; idx += splitSize {
		if idxTo = idx + splitSize; idxTo > l {
			idxTo = l
		}

		batch.Queue(sql, values[idx:idxTo])
	}

	return SendBatch(ctx, tx, &batch)
}

// SendBatch executes a batch and its pgx callbacks, returning the affected-row count only for commands without callbacks.
// Use IBatcher.SendBatch directly for batches that start a transaction with pgx.Batch.BeginTx.
func SendBatch(ctx context.Context, tx IBatcher, batch *pgx.Batch) (int64, error) {
	if batch.Len() == 0 {
		return 0, nil
	}

	var rowsAffected int64
	countRows := func(tag pgconn.CommandTag) error {
		rowsAffected += tag.RowsAffected()
		return nil
	}
	for _, query := range batch.QueuedQueries {
		if query.Fn == nil {
			query.Exec(countRows)
		}
	}
	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		return 0, fmt.Errorf("pgx.SendBatch: %w", err)
	}
	return rowsAffected, nil
}

// SendBatchQuery appends the batch results to dst and returns any error from reading or closing the batch.
// Use IBatcher.SendBatch directly for batches that start a transaction with pgx.Batch.BeginTx.
func SendBatchQuery[T any](ctx context.Context, tx IBatcher, batch *pgx.Batch, dst *[]T) (err error) {
	if batch.Len() == 0 {
		return nil
	}

	br := tx.SendBatch(ctx, batch)
	defer func() {
		if closeErr := br.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("pgx.SendBatchQuery close: %w", closeErr)
		}
	}()
	for i := range batch.Len() {
		rows, queryErr := br.Query()
		if queryErr != nil {
			return fmt.Errorf("pgx.SendBatchQuery query at index %d: %w", i, queryErr)
		}

		var dstBatch []T
		if scanErr := pgxscan.ScanAll(&dstBatch, rows); scanErr != nil {
			return fmt.Errorf("pgx.SendBatchQuery scan at index %d: %w", i, scanErr)
		}

		*dst = append(*dst, dstBatch...)
	}
	return nil
}

// InsertValuesPlain executes a query to insert a group of values.
// sql should be in the form "INSERT INTO table (col1, col2)" without VALUES.
// VALUES is added automatically.
func InsertValuesPlain(ctx context.Context, querier IQuerier, sql string, values []pgh.Args) error {
	if len(values) == 0 {
		return nil
	}

	var (
		args        = make(pgh.Args, 0, len(values[0])*len(values))
		sqlBuilder  strings.Builder
		columnCount = len(values[0])
	)
	_, _ = sqlBuilder.WriteString(sql)
	_, _ = sqlBuilder.WriteString(" VALUES ")
	for _, v := range values {
		if len(v) != columnCount {
			return fmt.Errorf("pgx.InsertValues: all values must have the same length. sql: %s", pgh.TruncSQL(sql))
		}
		args = append(args, v...)
	}

	for i := range values {
		if i != 0 {
			_, _ = sqlBuilder.WriteString(",")
		}
		_, _ = sqlBuilder.WriteString("(")
		for j := range columnCount {
			if j != 0 {
				_, _ = sqlBuilder.WriteString(",")
			}
			_, _ = fmt.Fprintf(&sqlBuilder, "$%d", i*columnCount+j+1)
		}
		_, _ = sqlBuilder.WriteString(")")
	}

	targetSQL := sqlBuilder.String()

	if _, err := querier.Exec(ctx, targetSQL, args...); err != nil {
		return fmt.Errorf("pgx.InsertValues: %w [%s]", err, pgh.TruncSQL(targetSQL))
	}

	return nil
}
