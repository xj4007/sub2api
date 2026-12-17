package repository

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAccountRepository_SetModelRateLimitIfLater_OnlyExtends(t *testing.T) {
	until := time.Now().Add(15 * time.Minute)

	t.Run("empty scope is a no-op", func(t *testing.T) {
		exec := &recordingSQLExecutor{result: rowsAffectedResult(1)}
		repo := newAccountRepositoryWithSQL(nil, exec, nil)

		updated, err := repo.SetModelRateLimitIfLater(context.Background(), 42, "  ", until, "openai_text_rate_limit_guard")

		require.NoError(t, err)
		require.False(t, updated)
		require.Empty(t, exec.execQueries)
	})

	t.Run("existing later cooldown is not shortened and no outbox is written", func(t *testing.T) {
		exec := &recordingSQLExecutor{result: rowsAffectedResult(0)}
		repo := newAccountRepositoryWithSQL(nil, exec, nil)

		updated, err := repo.SetModelRateLimitIfLater(context.Background(), 42, "gpt-6.3-astra", until, "openai_text_rate_limit_guard")

		require.NoError(t, err)
		require.False(t, updated)
		require.Len(t, exec.execQueries, 1)
		normalized := normalizeSQLWhitespace(exec.execQueries[0])
		require.Contains(t, normalized, "UPDATE accounts SET")
		require.Contains(t, normalized, "jsonb_set(")
		require.Contains(t, normalized, "ARRAY['model_rate_limits', $1]::text[]")
		require.Contains(t, normalized, "'rate_limit_reset_at'")
		require.Contains(t, normalized, "::timestamptz < $4::timestamptz")
		require.NotContains(t, strings.Join(exec.execQueries, "\n"), "scheduler_outbox")
	})

	t.Run("updated row enqueues the scheduler outbox", func(t *testing.T) {
		exec := &recordingSQLExecutor{result: rowsAffectedResult(1)}
		repo := newAccountRepositoryWithSQL(nil, exec, nil)

		updated, err := repo.SetModelRateLimitIfLater(context.Background(), 42, "gpt-6.3-astra", until, "openai_text_rate_limit_guard")

		require.NoError(t, err)
		require.True(t, updated)
		require.GreaterOrEqual(t, len(exec.execQueries), 2)
		require.Contains(t, strings.Join(exec.execQueries, "\n"), "scheduler_outbox")
	})
}

func TestAccountRepository_SetModelRateLimitIfLater_PropagatesExecError(t *testing.T) {
	exec := &recordingSQLExecutor{err: context.DeadlineExceeded}
	repo := newAccountRepositoryWithSQL(nil, exec, nil)

	updated, err := repo.SetModelRateLimitIfLater(context.Background(), 42, "gpt-6.3-astra", time.Now().Add(time.Minute), "reason")

	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, updated)
}
