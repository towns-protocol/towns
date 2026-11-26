package track_streams

import (
	"context"
	"runtime"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestSyncSessionRunnerDiscardCancelsContext(t *testing.T) {
	rootCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runner := newSyncSessionRunner(rootCtx, nil, nil, nil, 10, common.Address{}, nil, nil, nil)
	require.NoError(t, runner.syncCtx.Err())

	runner.discard()

	require.ErrorIs(t, runner.syncCtx.Err(), context.Canceled)
	require.ErrorIs(t, context.Cause(runner.syncCtx), errSyncSessionRunnerDiscarded)
	require.NoError(t, rootCtx.Err())
}

// Discarded runners must not stay registered with the long-lived root context.
func TestSyncSessionRunnerDiscardDoesNotRetainMemory(t *testing.T) {
	rootCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	heapInUse := func() uint64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapInuse
	}

	const n = 200_000
	before := heapInUse()
	for range n {
		newSyncSessionRunner(rootCtx, nil, nil, nil, 10, common.Address{}, nil, nil, nil).discard()
	}
	after := heapInUse()

	// Without discard each runner leaves a child context registered with rootCtx
	// (hundreds of bytes each, so tens of MB for n runners).
	var growth uint64
	if after > before {
		growth = after - before
	}
	require.Less(t, growth, uint64(8<<20), "heap grew by %d bytes", growth)
}
