package cache

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/log"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"
)

// diffTTLClient is a delta client of the node ttlTestNode for endpoints. It records the
// names of the resources that each response sends, and applies each response to its
// subscription as the delta server does.
type diffTTLClient struct {
	t     *testing.T
	cache *snapshotCache
	sub   stream.Subscription
	ch    chan DeltaResponse
	// cancel is the cancel function of the latest watch.
	cancel func()
	// open is true if the latest watch got no response, so the cache keeps it open.
	open bool
	// sent holds the response of each step: the names and the versions on the wire.
	sent []map[string]string
}

// newDiffTTLClient opens a wildcard watch on a cache whose node has snapshot, applies the
// first response, and sends the ACK. The ACK leaves an open watch that the cache checks with
// a diff when the snapshot changes.
func newDiffTTLClient(t *testing.T, snapshot *Snapshot) (*diffTTLClient, *snapshotCache) {
	t.Helper()
	c := newSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	require.NoError(t, c.SetSnapshot(context.Background(), ttlTestNode, snapshot))
	cl := &diffTTLClient{t: t, cache: c, sub: stream.NewDeltaSubscription(nil, nil, nil, true), ch: make(chan DeltaResponse, 4)}
	cl.watch("")
	require.Len(t, cl.sent, 1, "no first response")
	cl.watch("1")
	require.Len(t, cl.sent, 1, "the ACK of the first response must not get a response")
	return cl, c
}

// watch creates a watch for a request with the nonce, as the server does after a request.
// It records and applies the response if there is one.
func (c *diffTTLClient) watch(nonce string) {
	c.t.Helper()
	cancel, err := c.cache.CreateDeltaWatch(deltaRequest(nonce), c.sub, c.ch)
	require.NoError(c.t, err)
	c.cancel = cancel
	before := len(c.sent)
	c.drain()
	c.open = len(c.sent) == before
}

// drain records and applies each response that is ready.
func (c *diffTTLClient) drain() {
	c.t.Helper()
	for {
		select {
		case r := <-c.ch:
			applyDeltaResponse(&c.sub, r)
			versions := map[string]string{}
			for name, res := range resourcesByName(c.t, r) {
				versions[name] = res.GetVersion()
			}
			c.sent = append(c.sent, versions)
		default:
			return
		}
	}
}

// changeOutsideAResponse cancels the watch, as the server does before it changes the
// subscription, calls change, and creates the watch for the request that follows. If the
// cache answers that watch, the client acknowledges the answer, so that the cache holds
// an open watch at the end.
func (c *diffTTLClient) changeOutsideAResponse(change func(sub *stream.Subscription)) {
	c.t.Helper()
	c.cancel()
	change(&c.sub)
	c.watch("1")
	if !c.open {
		c.watch("2")
	}
	require.True(c.t, c.open, "the cache must hold an open watch")
}

// everSent returns the versions of name that the responses sent from the response at
// index from on.
func (c *diffTTLClient) everSent(from int, name string) []string {
	var versions []string
	for _, sent := range c.sent[from:] {
		if v, ok := sent[name]; ok {
			versions = append(versions, v)
		}
	}
	return versions
}

// TestDeltaChangeOfReturnedVersionsOutsideAResponseIsNotSkippedByDiff checks that a change
// of the returned versions that no snapshot response causes makes the next response
// include the reset names, also when a snapshot update that only touches other names
// follows. The cache checks such an update with the diff of the snapshot, so the
// subscription must not claim that its returned versions match a snapshot after the change.
func TestDeltaChangeOfReturnedVersionsOutsideAResponseIsNotSkippedByDiff(t *testing.T) {
	t.Parallel()
	ttl := new(time.Minute)
	tests := map[string]func(sub *stream.Subscription){
		// The server resets the names that the client rejected as expired after it
		// rejected a heartbeat (rejectHeartbeat), and the names that it sends alone after a
		// rejected update (isolateUnconfirmed).
		"reset after a rejected heartbeat": func(sub *stream.Subscription) {
			sub.ResetReturnedVersions(slices.Values([]string{"b"}))
		},
		// The client subscribes again to a name that it holds (the resend of #1593).
		"resubscribe resend": func(sub *stream.Subscription) {
			sub.UpdateResourceSubscriptions([]string{"b"}, nil)
		},
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			parent := endpointSnapshot(t, "1", endpointWithTTL("a", 1, ttl), endpointWithTTL("b", 1, ttl), endpointWithTTL("c", 1, nil))
			cl, c := newDiffTTLClient(t, parent)
			bBefore := cl.sent[0]["b"]

			cl.changeOutsideAResponse(change)
			afterChange := len(cl.sent)

			// An update of a, which the cache checks with the diff of the snapshot.
			child, err := parent.WithChangesWithTTLs(resource.EndpointType, "2", []types.ResourceWithTTL{endpointWithTTL("a", 2, ttl)}, nil)
			require.NoError(t, err)
			require.NoError(t, c.SetSnapshot(context.Background(), ttlTestNode, child))
			cl.drain()

			assert.EqualValues(t, 1, c.deltaUpdatesFromDiff.Load(), "the update must go through the diff path")
			assert.Equal(t, []string{bBefore}, cl.everSent(1, "b"), "b is sent again, one time")
			assert.Len(t, cl.everSent(afterChange, "a"), 1, "the update of a")
			assert.Empty(t, cl.everSent(1, "c"), "c did not change")
			// The client ends up current with the snapshot.
			assert.Equal(t, child.GetVersionMap(resource.EndpointType), cl.sub.ReturnedResources())
		})
	}
}

// TestWithChangesTTLOnlyChangeSendsUpdate checks that a change of only the TTL of a resource
// is a change in the change set of WithChangesWithTTLs, and sends an update through the diff
// path. The delta version of a resource with a TTL includes the TTL.
func TestWithChangesTTLOnlyChangeSendsUpdate(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		before, after *time.Duration
		wantSuffix    string
	}{
		"TTL changes":     {before: new(time.Second), after: new(2 * time.Second), wantSuffix: "+ttl=2000000000"},
		"TTL is added":    {before: nil, after: new(time.Second), wantSuffix: "+ttl=1000000000"},
		"TTL is removed":  {before: new(time.Second), after: nil, wantSuffix: ""},
		"another content": {before: new(time.Second), after: new(time.Second), wantSuffix: "+ttl=1000000000"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			res := endpointWithTTL("a", 1, tc.before)
			other := endpointWithTTL("b", 1, new(time.Minute))
			parent := endpointSnapshot(t, "1", res, other)
			cl, c := newDiffTTLClient(t, parent)

			updated := types.ResourceWithTTL{Resource: res.Resource, TTL: tc.after}
			wantHash := contentHash(t, res.Resource)
			if name == "another content" {
				// The same TTL with other content is the baseline: it sends an update too.
				updated = endpointWithTTL("a", 2, tc.after)
				wantHash = contentHash(t, updated.Resource)
			}
			child, err := parent.WithChangesWithTTLs(resource.EndpointType, "2", []types.ResourceWithTTL{updated}, nil)
			require.NoError(t, err)
			require.NoError(t, c.SetSnapshot(context.Background(), ttlTestNode, child))
			cl.drain()

			require.Len(t, cl.sent, 2, "the change of a must send an update")
			assert.Equal(t, map[string]string{"a": wantHash + tc.wantSuffix}, cl.sent[1])
			assert.EqualValues(t, 1, c.deltaUpdatesFromDiff.Load(), "the update must go through the diff path")

			// The versions of the derived snapshot are the versions of a fresh build.
			assert.Equal(t, freshVersionMap(t, child), child.VersionMap)
		})
	}
}

func TestWithChangesKeepsTTLNames(t *testing.T) {
	t.Parallel()
	ttl := new(time.Second)
	tests := map[string]struct {
		update []types.ResourceWithTTL
		remove []string
	}{
		"no change of TTL names": {update: []types.ResourceWithTTL{endpointWithTTL("c", 2, nil)}},
		"add a TTL name":         {update: []types.ResourceWithTTL{endpointWithTTL("d", 1, ttl)}},
		"remove a TTL name":      {remove: []string{"a"}},
		"remove a plain name":    {remove: []string{"c"}},
		"drop the TTL":           {update: []types.ResourceWithTTL{endpointWithTTL("a", 1, nil)}},
		"change the TTL":         {update: []types.ResourceWithTTL{endpointWithTTL("a", 1, new(2*time.Second))}},
		"add and remove":         {update: []types.ResourceWithTTL{endpointWithTTL("d", 1, ttl)}, remove: []string{"a", "c"}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			parent := endpointSnapshot(t, "1", endpointWithTTL("a", 1, ttl), endpointWithTTL("b", 1, ttl), endpointWithTTL("c", 1, nil))
			require.NoError(t, parent.ConstructVersionMap())
			child, err := parent.WithChangesWithTTLs(resource.EndpointType, "2", tc.update, tc.remove)
			require.NoError(t, err)
			require.NoError(t, child.ConstructVersionMap())
			require.NoError(t, child.ConstructVersionMap())
			// The cache built the child from the parent only after SetSnapshot, so build
			// it the way SetSnapshot does.
			derived, err := parent.WithChangesWithTTLs(resource.EndpointType, "2", tc.update, tc.remove)
			require.NoError(t, err)
			derived.buildVersionMapFromParent(parent)
			require.NotNil(t, derived.VersionMap, "built from the parent")
			require.NotNil(t, derived.ttlNames, "the index of the parent carries over")

			fresh := &Snapshot{Resources: derived.Resources}
			require.NoError(t, fresh.ConstructVersionMap())
			for typeURL, names := range fresh.ttlNames {
				got := slices.Clone(derived.ttlNames[typeURL])
				slices.Sort(got)
				want := slices.Clone(names)
				slices.Sort(want)
				assert.Equal(t, want, got, typeURL)
			}
			assert.Equal(t, fresh.VersionMap, derived.VersionMap)
		})
	}
}
