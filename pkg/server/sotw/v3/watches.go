package sotw

import (
	"context"
	"reflect"
	"sync"

	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"
)

// watches for all xDS resource types.
type watches struct {
	responders map[string]*watch

	// cases is a dynamic select case for the watched channels.
	cases []reflect.SelectCase
}

// newWatches creates and initializes watches.
func newWatches() watches {
	return watches{
		responders: make(map[string]*watch, int(types.UnknownType)),
		cases:      make([]reflect.SelectCase, 0),
	}
}

// addWatch creates a new watch entry in the watches map.
// Watches are sorted by typeURL.
func (w *watches) addWatch(typeURL string, watch *watch) {
	w.responders[typeURL] = watch
}

// close all open watches.
func (w *watches) close() {
	for _, watch := range w.responders {
		watch.close()
	}
}

// recomputeWatches rebuilds the known list of dynamic channels if needed.
func (w *watches) recompute(ctx context.Context, req <-chan *discovery.DiscoveryRequest) {
	w.cases = w.cases[:0] // Clear the existing cases while retaining capacity.

	w.cases = append(w.cases,
		reflect.SelectCase{
			Dir:  reflect.SelectRecv,
			Chan: reflect.ValueOf(ctx.Done()),
		}, reflect.SelectCase{
			Dir:  reflect.SelectRecv,
			Chan: reflect.ValueOf(req),
		},
	)

	for _, watch := range w.responders {
		w.cases = append(w.cases, reflect.SelectCase{
			Dir:  reflect.SelectRecv,
			Chan: reflect.ValueOf(watch.response),
		})
	}
}

// watch contains the necessary modifiable data for receiving resource responses.
type watch struct {
	cancel   func()
	response chan cache.Response

	sub stream.Subscription
	// Nonce of the latest response sent for this type
	nonce string
}

// close cancels an open watch.
func (w *watch) close() {
	if w.cancel != nil {
		w.cancel()
	}
}

// adsResponses routes the responses of an ordered ADS stream.
//
// The cache writes responses while holding its locks, and the stream loop needs those locks to
// create or cancel watches, so a write must never block waiting for the stream loop.
//   - Built-in types share one channel: the number of outstanding responses is bounded by the number of types,
//     and a single FIFO channel keeps the cache's response ordering.
//   - Custom types have no such bound, so each watch gets its own channel, drained by a goroutine for as long as
//     the watch is open, so the cache never blocks, even for a watcher that keeps writing. The goroutine queues the
//     responses and hands them over to the loop in order.
type adsResponses struct {
	// shared is the channel of the built-in types.
	shared chan cache.Response
	// custom receives the responses forwarded from the per-watch channels of custom types.
	// It is only written by forwarder goroutines, which hold no cache lock, so blocking on it is safe.
	custom chan cache.Response
	// done is closed when the stream ends, to release forwarder goroutines.
	done chan struct{}
}

func newADSResponses() *adsResponses {
	return &adsResponses{
		shared: make(chan cache.Response, int(types.UnknownType)),
		custom: make(chan cache.Response),
		done:   make(chan struct{}),
	}
}

// channel returns the channel the cache must write the responses of a new watch on typeURL to,
// and a release function to call when the watch is canceled or replaced.
func (r *adsResponses) channel(typeURL string) (chan cache.Response, func()) {
	if cache.GetResponseType(typeURL) != types.UnknownType {
		return r.shared, func() {}
	}

	ch := make(chan cache.Response, 1)
	stop := make(chan struct{})
	exited := make(chan struct{})
	var once sync.Once
	go func() {
		defer close(exited)
		// Keep receiving until released, even if the cache keeps writing to a watch: a write must never
		// wait for the stream loop. Responses are queued, in order, until the loop takes them.
		//
		// A watcher signals that a watch failed by closing its channel or writing a nil response. That
		// is reported once, in order, as errWatchClosed, and the channel is not read anymore: reading
		// a closed channel never blocks, and would queue nil responses forever.
		in := ch
		var queue []cache.Response
		for {
			var out chan<- cache.Response
			var head cache.Response
			if len(queue) > 0 {
				out, head = r.custom, queue[0]
			}
			select {
			case resp, ok := <-in:
				if !ok || resp == nil {
					in = nil
					resp = errWatchClosed
				}
				queue = append(queue, resp)
			case out <- head:
				queue[0] = nil
				queue = queue[1:]
			case <-stop:
				return
			case <-r.done:
				return
			}
		}
	}()
	// release must only be called by the stream loop, the only reader of custom. As the loop is
	// then not receiving, the forwarder cannot complete a send and exits through stop. Waiting for it
	// guarantees that a response of a replaced watch is never delivered after release returns, even
	// when stop and the send were both ready.
	return ch, func() {
		once.Do(func() { close(stop) })
		<-exited
	}
}

// errWatchClosed is delivered to the stream loop when a custom watch signals failure.
var errWatchClosed cache.Response = &cache.RawResponse{}
