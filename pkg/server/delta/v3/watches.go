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
	// single is true if the response has one resource and no removed resource. If the
	// client rejects the response, the client rejects the content of that resource.
	single bool
	// solo is true if the server sent the response to test one name that the client can
	// have lost. If the client rejects the response, the server stops the heartbeats of
	// the name.
	solo bool
}

// watch contains the necessary modifiables for receiving resource responses.
type watch struct {
	cancel func()

	// pending holds the unanswered responses of the type, oldest first. It has at most
	// maxPending entries. It is nil if there are none.
	pending []pendingResponse

	// confirmed maps each tracked name to the version that the client holds. A tracked
	// name is a name that the server sent with a TTL. The value "" means that the client
	// holds no version that the server knows. Only the answers of the client change the
	// map. The map is nil for a type without TTLs.
	confirmed map[string]string

	// rejected maps a tracked name to the version of the last update that the client
	// rejected. The answer to a later update of the name deletes the entry.
	rejected map[string]string
	// own maps a tracked name to the version of the last update that the client rejected
	// in a response with this resource only. The client certainly rejects this content. In
	// a larger response, a resource can be only a companion of the resource that the
	// client rejects.
	own map[string]string

	// solo holds the names that a rejected heartbeat of one name left without a version
	// that the client can hold. The server sends each of them in a response of its own.
	solo map[string]struct{}

	// isolate holds the names of a rejected response with more than one resource that
	// have no confirmed version. The server sends each group in halves, to find the
	// resource that the client rejects. The value is the number of the group. The names
	// of a group were in one rejected response.
	isolate map[string]int
	// isolateGroups is the number of the last isolate group.
	isolateGroups int

	// probe holds the names of a rejected heartbeat. The client can hold these names, but
	// the server does not know which of them the client rejects. The server sends these
	// names in smaller heartbeats. The value is the number of the group of the name. The
	// names of a group were in one rejected heartbeat. The next heartbeat splits each group
	// in halves. probe is nil if there are no such names.
	probe map[string]int
	// probeGroups is the number of the last probe group.
	probeGroups int

	// request is the request that the server passed to the latest CreateDeltaWatch call.
	// A response applies its changes to the subscription in place only if it answers this
	// request. A custom ConfigWatcher can deliver a response of an earlier watch after the
	// server cancels that watch. By then, the subscription can be different.
	request *cache.DeltaRequest

	subscription stream.Subscription

	// initial holds the versions of initial_resource_versions of the first request. The
	// client holds them until it accepts another version. A name leaves the map when the
	// watch starts to track it. initialOwned is true after the watch copied the map, so
	// that the watch does not change the map of the request.
	initial      map[string]string
	initialOwned bool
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
