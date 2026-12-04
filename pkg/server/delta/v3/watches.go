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
// several heartbeats unanswered, and a split sends several parts for each response.
const maxPending = 64

// pendingResponse is a response that the client has not answered. The server tracks only
// responses that have a resource with a TTL.
type pendingResponse struct {
	nonce string
	// held maps the name of each resource with a TTL in the response to the version that
	// the client holds before the response. This version can differ from the returned
	// version. The value "" means that the client holds no version.
	held map[string]string
	// heartbeat is true if the response is a heartbeat.
	heartbeat bool
	// part is true if the response is a part of a split recovery resend. The server
	// tracks every part, also a part without a TTL resource.
	part bool
	// suspect is true if the response is a heartbeat part that has only names of the
	// watch probe set.
	suspect bool
	// names and removed hold the names of the resources and of the removed resources of
	// a part.
	names, removed []string
}

// watch contains the necessary modifiables for receiving resource responses.
type watch struct {
	cancel func()

	// pending holds the unanswered responses of the type, oldest first. It has at most
	// maxPending entries. It is nil for a type without TTLs.
	pending []pendingResponse

	// split is true after a NACK made the cache send resources again. The server splits
	// the next response with resources in two parts.
	split bool

	// probe holds the names that have a held version, in a heartbeat that the client
	// rejected. The client can hold these names, so the server does not stop them. The
	// server sends them in smaller heartbeats to find the name that the client rejects.
	// The value is the number of the group of the name. The names of a group were in one
	// rejected heartbeat. The next heartbeat splits each group in halves. It is nil if
	// there are no such names.
	probe map[string]int
	// probeGroups is the number of the last group.
	probeGroups int

	// lost maps the name of a resource that a heartbeat NACK reset to the version that the
	// client can hold: the version before the reset. The server keeps it until the client
	// accepts the name again. The cache sends a reset name again with its current content.
	// If the client rejects that content, it still holds the old version. It is nil if
	// there are no such names.
	lost map[string]string

	subscription stream.Subscription
}

// addPending tracks a response that the client has not answered. If the watch tracks
// maxPending responses, it drops the oldest one.
func (w *watch) addPending(p pendingResponse) {
	if len(w.pending) == maxPending {
		n := copy(w.pending, w.pending[1:])
		clear(w.pending[n:])
		w.pending = w.pending[:n]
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

// answer drops the response at index i and all earlier responses. It returns the dropped
// response. The later responses stay in w.pending.
func (w *watch) answer(i int) (answered pendingResponse) {
	answered = w.pending[i]
	n := copy(w.pending, w.pending[i+1:])
	clear(w.pending[n:])
	w.pending = w.pending[:n]
	if n == 0 {
		w.pending = nil
	}
	return answered
}

// Cancel calls terminate and cancel.
func (w *watch) Cancel() {
	if w.cancel != nil {
		w.cancel()
	}
}
