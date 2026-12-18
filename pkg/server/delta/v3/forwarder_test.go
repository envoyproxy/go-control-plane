package delta

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/go-control-plane/pkg/cache/v3"
)

// A response of a released custom watch must never reach the stream loop, otherwise it could
// follow, and roll back, the response of the watch that replaced it.
func TestReleasedCustomWatchNeverDeliversStaleResponse(t *testing.T) {
	w := newWatches()
	defer close(w.done)

	// The test goroutine plays the stream loop: it is the only receiver, and it receives only
	// once release returned, as the loop does when it goes back to its select.
	delivered := 0
	for range 200 {
		ch, release := w.responseChannel("type.example.com/Custom")
		ch <- &cache.RawDeltaResponse{}
		release()

		timer := time.NewTimer(time.Millisecond)
		select {
		case <-w.customResponses:
			delivered++
		case <-timer.C:
		}
		timer.Stop()
	}
	require.Zero(t, delivered)
}

// A ConfigWatcher is not required to answer a watch only once. Writes of a persistent custom watch
// must never block on the stream loop, and the loop must receive every response, in order.
func TestPersistentCustomWatchNeverBlocksTheCache(t *testing.T) {
	w := newWatches()
	defer close(w.done)

	ch, release := w.responseChannel("type.example.com/Custom")
	defer release()

	const n = 50
	written := make(chan struct{})
	go func() {
		defer close(written)
		for i := range n {
			ch <- &cache.RawDeltaResponse{SystemVersionInfo: strconv.Itoa(i)}
		}
	}()
	select {
	case <-written:
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock: writing to a persistent custom watch blocked on the stream loop")
	}

	for i := range n {
		select {
		case resp := <-w.customResponses:
			require.Equal(t, strconv.Itoa(i), resp.(*cache.RawDeltaResponse).SystemVersionInfo)
		case <-time.After(5 * time.Second):
			t.Fatalf("response %d not delivered", i)
		}
	}
}

// A watcher may close a watch channel, or write a nil response, to signal that the watch failed.
// That must be reported once to the stream loop, not queued over and over.
func TestClosedCustomWatchIsReportedOnce(t *testing.T) {
	w := newWatches()
	defer close(w.done)

	ch, release := w.responseChannel("type.example.com/Custom")
	defer release()
	close(ch)

	select {
	case resp := <-w.customResponses:
		require.Equal(t, cache.DeltaResponse(deltaErrorResponse), resp)
	case <-time.After(5 * time.Second):
		t.Fatal("watch failure not reported")
	}
	select {
	case resp := <-w.customResponses:
		t.Fatalf("unexpected extra response %v after the failure", resp)
	case <-time.After(100 * time.Millisecond):
	}
}
