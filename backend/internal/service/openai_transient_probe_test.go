package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenAITransientProbeScope(t *testing.T) {
	s := newOpenAIAccountModelTransientState(4)
	now := time.Now()
	for _, id := range []int64{2, 8} {
		s.recordFailure(id, "upstream", now)
		s.recordFailure(id, "upstream", now)
	}
	ctx := WithOpenAITransientProbe(context.Background())
	require.True(t, s.blockedForSelection(ctx, 2, "upstream", now))
	at := now.Add(5 * time.Second)
	require.True(t, s.isBlocked(2, "upstream", at))
	require.False(t, s.blockedForSelection(ctx, 2, "upstream", at))
	require.False(t, s.blockedForSelection(ctx, 2, "UPSTREAM", at))
	require.True(t, s.blockedForSelection(ctx, 8, "upstream", at))
	require.True(t, s.isBlocked(2, "upstream", at))
	require.False(t, s.isBlocked(2, "another", at))
	s.recordFailure(2, "upstream", at)
	require.True(t, s.blockedForSelection(WithOpenAITransientProbe(context.Background()), 2, "upstream", at.Add(20*time.Second)))
	require.False(t, s.isBlocked(2, "upstream", at.Add(45*time.Second)))
}

func TestOpenAITransientProbeConcurrent(t *testing.T) {
	s := newOpenAIAccountModelTransientState(4)
	now := time.Now()
	s.recordFailure(2, "x", now)
	s.recordFailure(2, "x", now)
	at := now.Add(5 * time.Second)
	results := make(chan bool, 16)
	for i := 0; i < cap(results); i++ {
		go func() {
			ctx := WithOpenAITransientProbe(context.Background())
			results <- s.blockedForSelection(ctx, 2, "x", at)
		}()
	}
	count := 0
	for i := 0; i < cap(results); i++ {
		if !<-results {
			count++
		}
	}
	require.Equal(t, 1, count)
	s.recordSuccess(2, "x")
	require.False(t, s.isBlocked(2, "x", at))
}

func TestOpenAITransientProbeCancelAndRecovery(t *testing.T) {
	s := newOpenAIAccountModelTransientState(4)
	now := time.Now()
	s.recordFailure(2, "x", now)
	s.recordFailure(2, "x", now)
	at := now.Add(5 * time.Second)
	ctx, cancel := context.WithCancel(WithOpenAITransientProbe(context.Background()))
	cancel()
	require.True(t, s.blockedForSelection(ctx, 2, "x", at))
	require.False(t, s.blockedForSelection(WithOpenAITransientProbe(context.Background()), 2, "x", at))
	go func() {
		time.Sleep(20 * time.Millisecond)
		s.recordSuccess(2, "x")
	}()
	require.False(t, s.blockedForSelection(WithOpenAITransientProbe(context.Background()), 2, "x", at))
}
