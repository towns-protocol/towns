package track_streams

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/towns-protocol/towns/core/node/nodes"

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

func TestSyncStartupBackoff(t *testing.T) {
	var delay time.Duration
	for _, seconds := range []int{1, 2, 4, 8, 16, 32, 60, 60} {
		r := &syncSessionRunner{retryDelay: delay}
		r.syncStarted.Add(1)
		before := time.Now()
		r.startupFailed()
		r.WaitUntilStarted()
		delay = r.retryDelay
		require.Equal(t, time.Duration(seconds)*time.Second, delay)
		require.False(t, r.retryAt.Before(before.Add(delay)))
	}
}

func TestSyncStartupReplicaFailover(t *testing.T) {
	queue := make(chan *streamSyncInitRecord, 1)
	peers := nodes.NewStreamNodesWithLock(2, []common.Address{{1}, {2}}, common.Address{})
	record := &streamSyncInitRecord{remotes: peers}
	r := &syncSessionRunner{node: peers.GetStickyPeer(), relocateStreams: queue}
	// Healthy or full runners take the original replacement path.
	require.False(t, r.deferRetry(t.Context(), record))
	r.retryAt = time.Now().Add(time.Minute)
	require.True(t, r.deferRetry(t.Context(), record))
	require.Same(t, record, <-queue)
	require.NotEqual(t, r.node, peers.GetStickyPeer())
	// If the other peer also failed, don't send another immediate retry.
	r.node = peers.GetStickyPeer()
	r.retryAt = time.Now().Add(50 * time.Millisecond)
	require.True(t, r.deferRetry(t.Context(), record))
	require.Empty(t, queue)
	select {
	case got := <-queue:
		require.Same(t, record, got)
		require.Zero(t, got.coolingPeers)
	case <-time.After(time.Second):
		t.Fatal("stream was not retried")
	}
	r.retryAt = time.Now().Add(-time.Second)
	require.False(t, r.deferRetry(t.Context(), record))
}
