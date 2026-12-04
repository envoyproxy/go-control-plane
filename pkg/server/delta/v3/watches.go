package delta

import (
	"slices"

	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"
)

// watches for all delta xDS resource types.
type watches struct {
	deltaWatches map[string]watch

	// Opaque resources share a muxed channel
	deltaMuxedResponses chan cache.DeltaResponse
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
	}
}

// Cancel all watches.
func (w *watches) Cancel() {
	for _, watch := range w.deltaWatches {
		watch.Cancel()
	}

	close(w.deltaMuxedResponses)
}

// maxPending is the largest number of unanswered responses that a watch tracks. Envoy
// answers each response in order, so the normal number is 1. A slow client can leave
// several heartbeats unanswered, and a split sends several parts for each heartbeat.
const maxPending = 64

// pendingResponse is a response that the client has not answered.
type pendingResponse struct {
	nonce string
	// heartbeat is true if the response is a heartbeat.
	heartbeat bool
	// sent maps the name of each resource with a TTL in the response to its version. A
	// heartbeat lists all its resources here.
	sent map[string]string
	// forget lists the names that the client forgets if it accepts the response: the
	// resources without a TTL and the removed resources, if the watch tracks them.
	forget []string
}

// watch contains the necessary modifiables for receiving resource responses.
type watch struct {
	cancel func()

	// pending holds the unanswered responses of the type, oldest first. It has at most
	// maxPending entries. It is nil if there are none.
	pending []pendingResponse

	// confirmed maps each tracked name to the version that the client holds. A tracked
	// name is a name that the server sent with a TTL. The value "" means that the client
	// holds no version that the server knows. Only the answers of the client change it. It
	// is nil for a type without TTLs.
	confirmed map[string]string

	// rejected maps a tracked name to the version of the last update that the client
	// rejected. The answer to a later update of the name deletes the entry.
	rejected map[string]string

	// probe holds the names that a rejected heartbeat has. The client can hold them, but
	// the server does not know which of them it rejects. The server sends them in smaller
	// heartbeats. The value is the number of the group of the name. The names of a group
	// were in one rejected heartbeat. The next heartbeat splits each group in halves. It is
	// nil if there are no such names.
	probe map[string]int
	// probeGroups is the number of the last group.
	probeGroups int

	subscription stream.Subscription
}

// addPending tracks a response that the client has not answered. If the watch tracks
// maxPending responses, it drops the oldest one as if the client accepted it.
func (w *watch) addPending(p pendingResponse) {
	if len(w.pending) == maxPending {
		w.accept(w.pending[0])
		w.pending = slices.Delete(w.pending, 0, 1)
	}
	w.pending = append(w.pending, p)
}

// findPending returns the index of the unanswered response with the nonce, or -1 if
// there is none. A request without a nonce answers no response.
func (w *watch) findPending(nonce string) int {
	if nonce == "" {
		return -1
	}
	return slices.IndexFunc(w.pending, func(p pendingResponse) bool { return p.nonce == nonce })
}

// Cancel calls terminate and cancel.
func (w *watch) Cancel() {
	if w.cancel != nil {
		w.cancel()
	}
}
