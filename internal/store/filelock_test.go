package store_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rustyeddy/trader/internal/store"
	"github.com/rustyeddy/trader/internal/store/storetest"
)

func TestFileLock_OneHolderAtATimeAmongSimultaneousContenders(t *testing.T) {
	storetest.Root(t)
	const n = 16
	var won atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	locks := make(chan *store.FileLock, n)
	for range n {
		wg.Go(func() {
			<-start
			l, err := store.TryLockFile("x.lock")
			if err == nil {
				won.Add(1)
				locks <- l
				return
			}
			assert.ErrorIs(t, err, store.ErrLocked)
		})
	}
	close(start)
	wg.Wait()
	close(locks)
	assert.Equal(t, int32(1), won.Load(), "exactly one contender holds the lock")
	for l := range locks {
		require.NoError(t, l.Unlock())
	}
	l, err := store.TryLockFile("x.lock")
	require.NoError(t, err, "free again once released")
	require.NoError(t, l.Unlock())
}

func TestFileLock_WaitsForTheHolderOrTheContext(t *testing.T) {
	storetest.Root(t)
	held, err := store.TryLockFile("x.lock")
	require.NoError(t, err)
	require.NoError(t, held.SetInfo([]byte(`{"owner":"me"}`)))
	info, err := store.ReadLockInfo("x.lock")
	require.NoError(t, err)
	assert.JSONEq(t, `{"owner":"me"}`, string(info))

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	_, err = store.LockFile(ctx, "x.lock")
	require.ErrorIs(t, err, context.DeadlineExceeded)

	go func() {
		time.Sleep(80 * time.Millisecond)
		assert.NoError(t, held.Unlock())
	}()
	l, err := store.LockFile(context.Background(), "x.lock")
	require.NoError(t, err, "a waiter gets the lock once it is released")
	require.NoError(t, l.Unlock())
	require.NoError(t, l.Unlock(), "unlocking twice is harmless")

	info, err = store.ReadLockInfo("never.lock")
	require.NoError(t, err)
	assert.Empty(t, info)
}
