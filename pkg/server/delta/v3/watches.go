package delta

import (
	"sync"

	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"
)

// watches for all delta xDS resource types.
type watches struct {
	deltaWatches map[string]watch

	// Built-in resource types share a muxed channel. It is bounded by the number of built-in types,
	// and preserves the cache's response ordering which ADS relies on.
	deltaMuxedResponses chan cache.DeltaResponse

	// Responses of custom resource types, forwarded from their dedicated per-watch channels.
	// It is only written by forwarder goroutines, which hold no cache lock, so blocking on it is safe.
	customResponses chan cache.DeltaResponse

	// done is closed when the stream ends, to release forwarder goroutines.
	done chan struct{}
}

// newWatches creates and initializes watches.
func newWatches() watches {
	// deltaMuxedResponses needs a buffer to release go-routines populating it
	//
	// because deltaMuxedResponses can be populated by an update from the cache
	// and a request from the client, we need to create the channel with a buffer
	// size of 2x the number of types to avoid deadlocks.
	return watches{
		deltaWatches:        make(map[string]watch, int(types.UnknownType)),
		deltaMuxedResponses: make(chan cache.DeltaResponse, int(types.UnknownType)*2),
		customResponses:     make(chan cache.DeltaResponse),
		done:                make(chan struct{}),
	}
}

// responseChannel returns the channel the cache must write the responses of a new watch on typeURL to,
// and a release function to call when the watch is canceled or replaced.
//
// The cache writes responses while holding its locks, and the stream loop needs those locks to
// create or cancel watches, so a write must never block waiting for the stream loop.
//   - Built-in types share the muxed channel: the number of outstanding responses is bounded by the number of types.
//   - Custom types have no such bound, so each watch gets its own channel, drained by a goroutine for as long as
//     the watch is open, so the cache never blocks, even for a watcher that keeps writing. The goroutine queues the
//     responses and hands them over to the loop in order.
func (w *watches) responseChannel(typeURL string) (chan cache.DeltaResponse, func()) {
	if cache.GetResponseType(typeURL) != types.UnknownType {
		return w.deltaMuxedResponses, func() {}
	}

	ch := make(chan cache.DeltaResponse, 1)
	stop := make(chan struct{})
	exited := make(chan struct{})
	var once sync.Once
	go func() {
		defer close(exited)
		// Keep receiving until released, even if the cache keeps writing to a watch: a write must never
		// wait for the stream loop. Responses are queued, in order, until the loop takes them.
		//
		// A watcher signals that a watch failed by closing its channel or writing a nil response. That
		// is reported once, in order, as deltaErrorResponse, and the channel is not read anymore: reading
		// a closed channel never blocks, and would queue nil responses forever.
		in := ch
		var queue []cache.DeltaResponse
		for {
			var out chan<- cache.DeltaResponse
			var head cache.DeltaResponse
			if len(queue) > 0 {
				out, head = w.customResponses, queue[0]
			}
			select {
			case resp, ok := <-in:
				if !ok || resp == nil {
					in = nil
					resp = deltaErrorResponse
				}
				queue = append(queue, resp)
			case out <- head:
				queue[0] = nil
				queue = queue[1:]
			case <-stop:
				return
			case <-w.done:
				return
			}
		}
	}()
	// release must only be called by the stream loop, the only reader of customResponses. As the loop is
	// then not receiving, the forwarder cannot complete a send and exits through stop. Waiting for it
	// guarantees that a response of a replaced watch is never delivered after release returns, even
	// when stop and the send were both ready.
	return ch, func() {
		once.Do(func() { close(stop) })
		<-exited
	}
}

// Cancel all watches.
func (w *watches) Cancel() {
	for _, watch := range w.deltaWatches {
		watch.Cancel()
	}

	close(w.deltaMuxedResponses)
	close(w.done)
}

// watch contains the necessary modifiables for receiving resource responses.
type watch struct {
	cancel func()
	nonce  string

	subscription stream.Subscription
}

// Cancel calls terminate and cancel.
func (w *watch) Cancel() {
	if w.cancel != nil {
		w.cancel()
	}
}
