package delta

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/log"
	"github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"
)

func TestDeltaWatches(t *testing.T) {
	t.Run("watches response channels are properly closed when the watches are canceled", func(t *testing.T) {
		watches := newWatches()

		cancelCount := 0
		// create a few watches, and ensure that the cancel function are called and the channels are closed
		for i := range 5 {
			newWatch := watch{}
			if i%2 == 0 {
				newWatch.cancel = func() { cancelCount++ }
			}

			watches.deltaWatches[strconv.Itoa(i)] = newWatch
		}

		watches.Cancel()

		assert.Equal(t, 3, cancelCount)
	})
}

func TestWatchPending(t *testing.T) {
	w := watch{subscription: stream.NewDeltaSubscription([]string{"a"}, nil, nil, false)}
	assert.Equal(t, -1, w.findPending("1"))

	// The first entry has a TTL name. The list drops it as if the client accepted it.
	w.addPending(pendingResponse{nonce: "1", sent: map[string]string{"a": "v1"}})
	for i := 2; i <= maxPending+1; i++ {
		w.addPending(pendingResponse{nonce: strconv.Itoa(i)})
	}
	require.Len(t, w.pending, maxPending, "the list drops the oldest entry")
	assert.Equal(t, "2", w.pending[0].nonce)
	assert.Equal(t, -1, w.findPending("1"))
	assert.Equal(t, -1, w.findPending(""), "no nonce answers nothing")
	assert.Equal(t, map[string]string{"a": "v1"}, w.confirmed, "an overflow counts as an ACK")
}

func TestWatchAnswer(t *testing.T) {
	logger := log.NewDefaultLogger()
	newWatch := func() *watch {
		w := &watch{subscription: stream.NewDeltaSubscription([]string{"a", "b"}, nil, nil, false)}
		w.addPending(pendingResponse{nonce: "1", sent: map[string]string{"a": "v1"}})
		w.addPending(pendingResponse{nonce: "2", sent: map[string]string{"a": "v2", "b": "v1"}})
		w.addPending(pendingResponse{nonce: "3", sent: map[string]string{"b": "v2"}})
		return w
	}

	t.Run("an ACK answers the earlier responses too", func(t *testing.T) {
		w := newWatch()
		w.answer(w.findPending("2"), false, logger)
		assert.Equal(t, map[string]string{"a": "v2", "b": "v1"}, w.confirmed)
		require.Len(t, w.pending, 1)
		assert.Equal(t, "3", w.pending[0].nonce)
	})
	t.Run("a NACK changes no confirmed version of the answered response", func(t *testing.T) {
		w := newWatch()
		w.answer(w.findPending("2"), true, logger)
		assert.Equal(t, map[string]string{"a": "v1", "b": ""}, w.confirmed, "the earlier response counts as an ACK")
		assert.Equal(t, map[string]string{"a": "v2", "b": "v1"}, w.rejected)
	})
	t.Run("the last answer empties the list", func(t *testing.T) {
		w := newWatch()
		w.answer(2, false, logger)
		assert.Nil(t, w.pending)
	})
}

func TestNewUpdateEntry(t *testing.T) {
	ttl := durationpb.New(time.Minute)
	response := &discovery.DeltaDiscoveryResponse{
		Resources: []*discovery.Resource{
			{Name: "a", Version: "v1", Ttl: ttl},
			{Name: "b", Version: "v1"},
			{Name: "c", Version: "v1"},
		},
		RemovedResources: []string{"d", "e"},
	}

	t.Run("a watch without tracked names tracks only the TTL names", func(t *testing.T) {
		var w watch
		p, ok := w.newUpdateEntry(response)
		require.True(t, ok)
		assert.Equal(t, map[string]string{"a": "v1"}, p.sent)
		assert.Empty(t, p.forget)
		assert.Equal(t, map[string]string{"a": ""}, w.confirmed)
	})
	t.Run("a response without TTLs makes no entry", func(t *testing.T) {
		var w watch
		_, ok := w.newUpdateEntry(&discovery.DeltaDiscoveryResponse{Resources: response.GetResources()[1:], RemovedResources: []string{"d"}})
		assert.False(t, ok)
		assert.Nil(t, w.confirmed)
	})
	t.Run("a tracked name that the response sends without a TTL is forgotten on an ACK", func(t *testing.T) {
		w := watch{confirmed: map[string]string{"b": "v0", "d": "v0"}}
		p, ok := w.newUpdateEntry(response)
		require.True(t, ok)
		assert.ElementsMatch(t, []string{"b", "d"}, p.forget, "b has no TTL, d is removed")
	})
	t.Run("an unanswered update tracks its names", func(t *testing.T) {
		w := watch{pending: []pendingResponse{{nonce: "1", sent: map[string]string{"c": "v0"}}}}
		p, ok := w.newUpdateEntry(&discovery.DeltaDiscoveryResponse{Resources: response.GetResources()[2:]})
		require.True(t, ok)
		assert.Equal(t, []string{"c"}, p.forget)
	})
}

func TestSyncHeld(t *testing.T) {
	newWatch := func() *watch {
		w := &watch{subscription: stream.NewDeltaSubscription([]string{"a", "b", "c"}, nil, nil, false)}
		w.subscription.SetReturnedResources(map[string]string{"a": "v2", "b": "v1", "c": "v2"})
		w.confirmed = map[string]string{"a": "v1", "b": "v1", "c": ""}
		return w
	}

	t.Run("a name has a held version if the confirmed version is not the returned one", func(t *testing.T) {
		w := newWatch()
		w.syncHeld()
		assert.Equal(t, map[string]string{"a": "v1", "c": ""}, w.subscription.HeldVersions())
	})
	t.Run("an unanswered update stops the heartbeats of its names", func(t *testing.T) {
		w := newWatch()
		w.pending = []pendingResponse{{nonce: "1", sent: map[string]string{"b": "v1"}}}
		w.syncHeld()
		assert.Equal(t, map[string]string{"a": "v1", "b": "", "c": ""}, w.subscription.HeldVersions())
	})
	t.Run("a name that is not tracked has no held version", func(t *testing.T) {
		w := newWatch()
		w.syncHeld()
		delete(w.confirmed, "a")
		w.confirmed["b"] = "v2"
		w.syncHeld()
		assert.Equal(t, map[string]string{"b": "v2", "c": ""}, w.subscription.HeldVersions())
		w.confirmed["b"] = "v1"
		w.syncHeld()
		assert.Equal(t, map[string]string{"c": ""}, w.subscription.HeldVersions())
	})
	t.Run("an earlier copy of the subscription keeps its held versions", func(t *testing.T) {
		w := newWatch()
		w.syncHeld()
		earlier := w.subscription
		w.confirmed["a"] = "v2"
		w.syncHeld()
		assert.Equal(t, map[string]string{"a": "v1", "c": ""}, earlier.HeldVersions())
		assert.Equal(t, map[string]string{"c": ""}, w.subscription.HeldVersions())
	})
}

func TestRejectHeartbeat(t *testing.T) {
	newWatch := func(returned, confirmed, rejected map[string]string) *watch {
		w := &watch{subscription: stream.NewDeltaSubscription([]string{"a", "b", "c"}, nil, nil, false)}
		w.subscription.SetReturnedResources(returned)
		w.confirmed, w.rejected = confirmed, rejected
		return w
	}
	heartbeat := func(names ...string) pendingResponse {
		p := pendingResponse{heartbeat: true, sent: map[string]string{}}
		for _, name := range names {
			p.sent[name] = "v1"
		}
		return p
	}

	t.Run("a name with the confirmed version as returned version is reset", func(t *testing.T) {
		w := newWatch(map[string]string{"a": "v1", "b": "v1"}, map[string]string{"a": "v1", "b": "v1"}, nil)
		w.rejectHeartbeat(heartbeat("a", "b"))
		assert.Equal(t, map[string]string{"a": "", "b": ""}, w.subscription.ReturnedResources())
		assert.Empty(t, w.probe)
	})
	t.Run("a name with a rejected update is probed", func(t *testing.T) {
		w := newWatch(map[string]string{"a": "v2", "b": "v1"}, map[string]string{"a": "v1", "b": "v1"}, map[string]string{"a": "v2"})
		w.rejectHeartbeat(heartbeat("a", "b"))
		assert.Equal(t, map[string]string{"a": "v2", "b": ""}, w.subscription.ReturnedResources())
		assert.Equal(t, map[string]int{"a": 1}, w.probe)
	})
	t.Run("a rejected resend of the confirmed version is probed", func(t *testing.T) {
		w := newWatch(map[string]string{"a": "v1", "b": "v1"}, map[string]string{"a": "v1", "b": "v1"}, map[string]string{"a": "v1", "b": "v1"})
		w.rejectHeartbeat(heartbeat("a", "b"))
		assert.Equal(t, map[string]string{"a": "v1", "b": "v1"}, w.subscription.ReturnedResources())
		assert.Equal(t, map[string]int{"a": 1, "b": 1}, w.probe)
	})
	t.Run("a name that the server never confirmed is reset", func(t *testing.T) {
		w := newWatch(map[string]string{"a": "v1"}, nil, nil)
		w.rejectHeartbeat(heartbeat("a"))
		assert.Equal(t, map[string]string{"a": ""}, w.subscription.ReturnedResources())
	})
	t.Run("the rejection of a heartbeat with one name whose own content was rejected stops it", func(t *testing.T) {
		w := newWatch(map[string]string{"a": "v2"}, map[string]string{"a": "v1"}, map[string]string{"a": "v2"})
		w.own = map[string]string{"a": "v2"}
		w.probe = map[string]int{"a": 1}
		w.rejectHeartbeat(heartbeat("a"))
		assert.Equal(t, map[string]string{"a": ""}, w.confirmed)
		assert.Equal(t, map[string]string{"a": ""}, w.subscription.HeldVersions())
		assert.Empty(t, w.probe)
		assert.Empty(t, w.solo)
	})
	t.Run("the rejection of a heartbeat with one name that shared a rejected update resets it alone", func(t *testing.T) {
		w := newWatch(map[string]string{"a": "v1"}, map[string]string{"a": "v1"}, map[string]string{"a": "v1"})
		w.rejectHeartbeat(heartbeat("a"))
		assert.Equal(t, map[string]string{"a": "v1"}, w.confirmed)
		assert.Equal(t, map[string]string{"a": ""}, w.subscription.ReturnedResources())
		assert.Contains(t, w.solo, "a")
	})
	t.Run("a name with an unanswered update is left to that update", func(t *testing.T) {
		w := newWatch(map[string]string{"a": "v2"}, map[string]string{"a": "v1"}, nil)
		w.pending = []pendingResponse{{nonce: "2", sent: map[string]string{"a": "v2"}}}
		w.rejectHeartbeat(heartbeat("a"))
		assert.Equal(t, map[string]string{"a": "v2"}, w.subscription.ReturnedResources())
		assert.Empty(t, w.probe)
		assert.Equal(t, map[string]string{"a": "v1"}, w.confirmed)
	})
	t.Run("a name that the client no longer requests changes nothing", func(t *testing.T) {
		w := newWatch(map[string]string{"a": "v1", "x": "v1"}, map[string]string{"a": "v1", "x": "v1"}, nil)
		w.rejectHeartbeat(heartbeat("a", "x"))
		assert.Equal(t, map[string]string{"a": "v1", "x": "v1"}, w.subscription.ReturnedResources())
		assert.Empty(t, w.probe)
	})
}

func TestSplitHeartbeat(t *testing.T) {
	resources := func(names ...string) []*discovery.Resource {
		var rs []*discovery.Resource
		for _, name := range names {
			rs = append(rs, &discovery.Resource{Name: name})
		}
		return rs
	}
	names := func(parts []*discovery.DeltaDiscoveryResponse) [][]string {
		var out [][]string
		for _, part := range parts {
			out = append(out, responseNames(part))
		}
		return out
	}
	response := &discovery.DeltaDiscoveryResponse{Resources: resources("e", "d", "c", "b", "a")}

	assert.Nil(t, splitHeartbeat(response, map[string]int{"x": 1}), "no probe name")
	assert.Equal(t, [][]string{{"c", "e"}, {"a"}, {"b"}, {"d"}},
		names(splitHeartbeat(response, map[string]int{"a": 1, "b": 2, "d": 2})),
		"the other names first, then each group, a group of two in halves")
	assert.Equal(t, [][]string{{"a"}, {"b", "c"}},
		names(splitHeartbeat(&discovery.DeltaDiscoveryResponse{Resources: resources("c", "b", "a")}, map[string]int{"a": 1, "b": 1, "c": 1})))
}

func TestSplitUpdate(t *testing.T) {
	resources := func(names ...string) []*discovery.Resource {
		var rs []*discovery.Resource
		for _, name := range names {
			rs = append(rs, &discovery.Resource{Name: name})
		}
		return rs
	}
	response := &discovery.DeltaDiscoveryResponse{Resources: resources("a", "b", "c"), RemovedResources: []string{"x"}}

	parts, flags := splitUpdate(response, map[string]struct{}{"y": {}}, nil)
	assert.Equal(t, []*discovery.DeltaDiscoveryResponse{response}, parts)
	assert.Nil(t, flags, "no solo name")

	parts, flags = splitUpdate(response, map[string]struct{}{"b": {}, "c": {}}, nil)
	require.Len(t, parts, 3)
	assert.Equal(t, []bool{false, true, true}, flags)
	assert.Equal(t, []string{"a"}, responseNames(parts[0]))
	assert.Equal(t, []string{"x"}, parts[0].GetRemovedResources(), "removed resources stay in the first part")
	assert.Equal(t, []string{"b"}, responseNames(parts[1]))
	assert.Equal(t, []string{"c"}, responseNames(parts[2]))

	parts, flags = splitUpdate(&discovery.DeltaDiscoveryResponse{Resources: resources("b")}, map[string]struct{}{"b": {}}, nil)
	require.Len(t, parts, 1, "a response with only a solo name has one part")
	assert.Equal(t, []bool{true}, flags)
}

func TestSplitUpdateIsolateGroups(t *testing.T) {
	var resources []*discovery.Resource
	for _, name := range []string{"e", "d", "c", "b", "a"} {
		resources = append(resources, &discovery.Resource{Name: name})
	}
	response := &discovery.DeltaDiscoveryResponse{Resources: resources}

	parts, flags := splitUpdate(response, nil, map[string]int{"a": 1, "b": 1, "c": 1, "d": 2})
	require.Len(t, parts, 4)
	assert.Equal(t, []bool{false, false, false, false}, flags)
	assert.Equal(t, []string{"e"}, responseNames(parts[0]), "the other names come first")
	assert.Equal(t, []string{"a"}, responseNames(parts[1]), "a group goes in halves")
	assert.Equal(t, []string{"b", "c"}, responseNames(parts[2]))
	assert.Equal(t, []string{"d"}, responseNames(parts[3]), "a group of one goes alone")
}

func TestIsolateUnconfirmed(t *testing.T) {
	newWatch := func() *watch {
		w := &watch{subscription: stream.NewDeltaSubscription([]string{"a", "b", "c"}, nil, nil, false)}
		w.subscription.SetReturnedResources(map[string]string{"a": "v1", "b": "v1", "c": "v1"})
		w.confirmed = map[string]string{"a": "", "b": "", "c": "v0"}
		return w
	}
	sent := map[string]string{"a": "v1", "b": "v1", "c": "v1"}

	t.Run("names without a confirmed version are reset and grouped", func(t *testing.T) {
		w := newWatch()
		w.reject(pendingResponse{sent: sent})
		assert.Equal(t, map[string]int{"a": 1, "b": 1}, w.isolate)
		assert.Equal(t, map[string]string{"a": "", "b": "", "c": "v1"}, w.subscription.ReturnedResources())
		assert.Equal(t, map[string]string{"c": "v0"}, map[string]string{"c": w.confirmed["c"]}, "a confirmed version stays")
	})
	t.Run("a response with one resource decides the name", func(t *testing.T) {
		w := newWatch()
		w.reject(pendingResponse{sent: map[string]string{"a": "v1"}, single: true})
		assert.Empty(t, w.isolate)
		assert.Equal(t, map[string]string{"a": "v1"}, w.own)
	})
	t.Run("a name with an unanswered update is left to that update", func(t *testing.T) {
		w := newWatch()
		w.pending = []pendingResponse{{nonce: "2", sent: map[string]string{"a": "v2"}}}
		w.reject(pendingResponse{sent: sent})
		assert.Equal(t, map[string]int{"b": 1}, w.isolate)
	})
}

func TestRejectSoloResend(t *testing.T) {
	w := &watch{subscription: stream.NewDeltaSubscription([]string{"a"}, nil, nil, false)}
	w.confirmed = map[string]string{"a": "v1"}
	w.reject(pendingResponse{sent: map[string]string{"a": "v1"}, single: true, solo: true})
	assert.Equal(t, map[string]string{"a": ""}, w.confirmed, "a rejected solo resend stops the name")
	assert.Equal(t, map[string]string{"a": "v1"}, w.own)

	w = &watch{subscription: stream.NewDeltaSubscription([]string{"a", "b"}, nil, nil, false)}
	w.confirmed = map[string]string{"a": "v1", "b": "v1"}
	w.reject(pendingResponse{sent: map[string]string{"a": "v1", "b": "v1"}})
	assert.Equal(t, map[string]string{"a": "v1", "b": "v1"}, w.confirmed)
	assert.Empty(t, w.own, "a response with two resources does not decide a name")
}

func responseNames(resp *discovery.DeltaDiscoveryResponse) []string {
	names := make([]string, 0, len(resp.GetResources()))
	for _, r := range resp.GetResources() {
		names = append(names, r.GetName())
	}
	return names
}

func TestHasUntracked(t *testing.T) {
	sub := stream.NewDeltaSubscription([]string{"a", "collection/*"}, nil, nil, false)
	wildcard := stream.NewDeltaSubscription(nil, nil, nil, true)

	assert.False(t, hasUntracked(sub, map[string]string{"a": "v1"}))
	assert.False(t, hasUntracked(sub, map[string]string{"a": "v1", "collection/x": "v1"}), "a prefix match tracks the name")
	assert.True(t, hasUntracked(sub, map[string]string{"a": "v1", "other": "v1"}))
	assert.False(t, hasUntracked(wildcard, map[string]string{"other": "v1"}))
}

func TestNewServerWithNilLogger(t *testing.T) {
	s, ok := NewServer(t.Context(), nil, nil, WithLogger(nil)).(*server)
	require.True(t, ok)
	require.NotNil(t, s.opts.Logger, "a nil logger must not make the server panic")

	// An answer to a later response logs the earlier one. A nil logger would panic here.
	w := &watch{subscription: stream.NewDeltaSubscription([]string{"a"}, nil, nil, false)}
	w.addPending(pendingResponse{nonce: "1", sent: map[string]string{"a": "v1"}})
	w.addPending(pendingResponse{nonce: "2"})
	assert.NotPanics(t, func() { w.answer(1, false, s.opts.Logger) })
	assert.Equal(t, map[string]string{"a": "v1"}, w.confirmed)
}

func TestTrackFirstSendPrefersInitialVersion(t *testing.T) {
	initial := map[string]string{"a": "v1", "b": "v1"}
	w := &watch{initial: initial, subscription: stream.NewDeltaSubscription([]string{"a", "b", "c"}, nil, initial, false)}
	// A rejected update without a TTL changed the returned version of a.
	w.subscription.SetReturnedResources(map[string]string{"a": "v2", "b": "v1", "c": "v7"})

	w.trackFirstSend("a")
	w.trackFirstSend("c")
	assert.Equal(t, map[string]string{"a": "v1", "c": "v7"}, w.confirmed, "the initial version has priority")
	assert.Equal(t, map[string]string{"b": "v1"}, w.initial)
	assert.Equal(t, map[string]string{"a": "v1", "b": "v1"}, initial, "the map of the request stays")
	w.trackFirstSend("b")
	assert.Nil(t, w.initial, "the watch releases the empty map")

	w.confirmed["a"] = "v3"
	w.trackFirstSend("a")
	assert.Equal(t, "v3", w.confirmed["a"], "a tracked name keeps its version")
}

func TestForgetUntrackedDropsInitialVersions(t *testing.T) {
	initial := map[string]string{"a": "v1", "b": "v1"}
	w := &watch{initial: initial, subscription: stream.NewDeltaSubscription([]string{"a", "b"}, nil, initial, false)}

	// The client unsubscribes from a, and then subscribes again. The server cannot use the
	// initial version of a any more.
	w.subscription.UpdateResourceSubscriptions(nil, []string{"a"})
	w.forgetUntracked()
	assert.Equal(t, map[string]string{"b": "v1"}, w.initial)
	assert.Equal(t, map[string]string{"a": "v1", "b": "v1"}, initial, "the map of the request stays")
	w.subscription.UpdateResourceSubscriptions([]string{"a"}, nil)
	w.subscription.SetReturnedResources(map[string]string{"a": "v5", "b": "v1"})
	w.trackFirstSend("a")
	assert.Equal(t, "v5", w.confirmed["a"], "the seed is not the stale initial version")

	// The watch releases the map when it has no name left.
	w.subscription.UpdateResourceSubscriptions(nil, []string{"b"})
	w.forgetUntracked()
	assert.Nil(t, w.initial)
	assert.False(t, w.initialOwned)
}
