// Copyright 2026 Canonical Ltd.
// Licensed under the AGPLv3, see LICENCE file for details.

package database

import "context"

type batchableKey struct{}

// WithBatchable marks a transaction as eligible for write batching.
// The marker is consumed by the transaction runner; callbacks receive a
// context with the marker removed so nested transactions cannot accidentally
// join the same batch connection.
func WithBatchable(ctx context.Context) context.Context {
	return context.WithValue(ctx, batchableKey{}, true)
}

// WithoutBatchable returns a context where the batchable marker is cleared.
func WithoutBatchable(ctx context.Context) context.Context {
	return context.WithValue(ctx, batchableKey{}, false)
}

// IsBatchable reports whether the context requests a batchable transaction.
func IsBatchable(ctx context.Context) bool {
	batchable, _ := ctx.Value(batchableKey{}).(bool)
	return batchable
}
