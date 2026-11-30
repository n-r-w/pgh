package conn

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// TestErrorWrapperSendBatchDoesNotBeginTransaction verifies that a rejected batch has no transaction.
func TestErrorWrapperSendBatchDoesNotBeginTransaction(t *testing.T) {
	t.Parallel()

	// Arrange an unavailable connection and a batch that would begin a transaction.
	connectionErr := errors.New("connection unavailable")
	connection := NewDatabaseErrorWrapper(connectionErr)
	batch := new(pgx.Batch)
	batch.BeginTx(pgx.TxOptions{})
	batch.Queue("SELECT 1")

	// Act by attempting to send the batch.
	results := connection.SendBatch(t.Context(), batch)

	// Assert that no transaction began and closing the batch reports the connection error.
	require.Nil(t, results.Tx())
	require.ErrorIs(t, results.Close(), connectionErr)
}
