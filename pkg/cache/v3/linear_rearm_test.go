package cache

import (
	"fmt"
	"maps"
	"math/rand"
	"sort"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	endpoint "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"
)

func TestChangeLog(t *testing.T) {
	l := changeLog{limit: 4}
	names, ok := l.since(0)
	assert.True(t, ok)
	assert.Empty(t, names)

	l.record(1, []string{"a"})
	l.record(2, nil) // nothing modified: not kept
	l.record(3, []string{"b", "c"})
	names, ok = l.since(0)
	assert.True(t, ok)
	assert.ElementsMatch(t, []string{"a", "b", "c"}, names)
	names, ok = l.since(1)
	assert.True(t, ok)
	assert.ElementsMatch(t, []string{"b", "c"}, names)
	names, ok = l.since(3)
	assert.True(t, ok)
	assert.Empty(t, names)

	// Going over the limit drops the oldest version, which is then not covered.
	l.record(4, []string{"d", "e"})
	_, ok = l.since(0)
	assert.False(t, ok)
	names, ok = l.since(1)
	assert.True(t, ok)
	assert.ElementsMatch(t, []string{"b", "c", "d", "e"}, names)

	// An update over the limit forgets everything before it, and is not kept.
	l.record(5, []string{"1", "2", "3", "4", "5"})
	_, ok = l.since(4)
	assert.False(t, ok)
	names, ok = l.since(5)
	assert.True(t, ok)
	assert.Empty(t, names)

	// A log with no limit covers only the current version.
	off := changeLog{}
	off.record(1, []string{"a"})
	_, ok = off.since(0)
	assert.False(t, ok)
	_, ok = off.since(1)
	assert.True(t, ok)
}

// rearmStream behaves like a delta server stream for a wildcard subscription. With track, it applies
// the changes of responses in place and keeps the returned snapshot, as the delta server does for a
// response with a change set. Otherwise it replaces the returned resources, as it did before.
type rearmStream struct {
	c       *LinearCache
	track   bool
	sub     stream.Subscription
	req     *DeltaRequest
	ch      chan DeltaResponse
	cancel  func()
	open    bool
	rearmAt int
	nonce   int
	lazy    int
}

func newRearmStream(tb testing.TB, c *LinearCache, track bool, initial map[string]string) *rearmStream {
	tb.Helper()
	s := &rearmStream{c: c, track: track, sub: stream.NewDeltaSubscription(nil, nil, initial, true)}
	s.watch(tb, &DeltaRequest{TypeUrl: c.typeURL})
	return s
}

func (s *rearmStream) watch(tb testing.TB, req *DeltaRequest) {
	tb.Helper()
	s.req = req
	s.ch = make(chan DeltaResponse, 1)
	cancel, err := s.c.CreateDeltaWatch(req, s.sub, s.ch)
	require.NoError(tb, err)
	s.cancel, s.open = cancel, true
}

func (s *rearmStream) rearm(tb testing.TB) {
	tb.Helper()
	s.nonce++
	s.watch(tb, &DeltaRequest{TypeUrl: s.c.typeURL, ResponseNonce: strconv.Itoa(s.nonce)})
}

// receive returns the response the stream got, if any, and records it as the delta server does.
func (s *rearmStream) receive(tb testing.TB) DeltaResponse {
	tb.Helper()
	select {
	case resp := <-s.ch:
		s.open = false
		raw, ok := resp.(*RawDeltaResponse)
		require.True(tb, ok)
		if raw.baseReturned != nil {
			s.lazy++
		}
		if updated, removed, snapshot, ok := raw.ReturnedResourcesChanges(); s.track && ok && raw.GetDeltaRequest() == s.req {
			s.sub.ApplyReturnedResources(updated, removed, snapshot)
		} else {
			s.sub.SetReturnedResources(resp.GetReturnedResources())
		}
		return resp
	default:
		return nil
	}
}

func describeDelta(tb testing.TB, resp DeltaResponse) string {
	tb.Helper()
	dr, err := resp.GetDeltaDiscoveryResponse()
	require.NoError(tb, err)
	var names []string
	for _, r := range dr.GetResources() {
		names = append(names, r.GetName()+"@"+r.GetVersion())
	}
	removed := append([]string(nil), dr.GetRemovedResources()...)
	sort.Strings(names)
	sort.Strings(removed)
	return fmt.Sprint(names, removed, dr.GetSystemVersionInfo())
}

// TestLinearWildcardRearmMatchesFullScan applies the same random operations to two caches, one with
// streams using the returned snapshot and one with streams that do not, and requires identical
// responses and returned resources. Streams re-arm a few updates after their response.
func TestLinearWildcardRearmMatchesFullScan(t *testing.T) {
	for name, kind := range wcKinds() {
		t.Run(name, func(t *testing.T) {
			for seed, limit := range []int{defaultChangeLogLimit, defaultChangeLogLimit, 3, 0} {
				runRearmDifferential(t, kind, int64(seed+1), limit)
			}
		})
	}
}

func runRearmDifferential(t *testing.T, kind wcKind, seed int64, limit int) {
	t.Helper()
	const pool, steps = 60, 150
	rnd := rand.New(rand.NewSource(seed)) //nolint:gosec // deterministic test data
	fast := NewLinearCache(kind.typeURL, WithChangeLogLimit(limit))
	ref := NewLinearCache(kind.typeURL)
	pick := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("r%03d", rnd.Intn(pool))
		}
		return out
	}
	apply := func(f func(c *LinearCache) error) {
		require.NoError(t, f(fast))
		require.NoError(t, f(ref))
	}

	var fs, rs []*rearmStream
	connect := func(stale bool) {
		var initial map[string]string
		if stale {
			initial = map[string]string{"ghost": "x"}
			for _, n := range pick(20) {
				initial[n] = "old"
			}
		}
		fs = append(fs, newRearmStream(t, fast, true, maps.Clone(initial)))
		rs = append(rs, newRearmStream(t, ref, false, maps.Clone(initial)))
	}
	lazy := 0
	compare := func(step int) {
		for i := range fs {
			f, r := fs[i], rs[i]
			fr, rr := f.receive(t), r.receive(t)
			require.Equal(t, rr == nil, fr == nil, "seed %d step %d stream %d: response mismatch", seed, step, i)
			if fr != nil {
				require.Equal(t, describeDelta(t, rr), describeDelta(t, fr), "seed %d step %d stream %d", seed, step, i)
				require.Equal(t, r.sub.ReturnedResources(), f.sub.ReturnedResources(), "seed %d step %d stream %d: returned resources", seed, step, i)
				f.rearmAt = step + (i*7+step*3)%4
				r.rearmAt = f.rearmAt
			}
		}
		for i := range fs {
			if !fs[i].open && fs[i].rearmAt <= step {
				fs[i].rearm(t)
				rs[i].rearm(t)
			}
		}
	}

	seedRes := map[string]types.Resource{}
	for _, n := range pick(20) {
		seedRes[n] = kind.mk(n, 0)
	}
	apply(func(c *LinearCache) error { return c.UpdateResources(maps.Clone(seedRes), nil) })
	connect(false)
	connect(false)
	connect(true)
	compare(0)

	for step := 1; step <= steps; step++ {
		switch op := rnd.Intn(10); {
		case op <= 3:
			upd := map[string]types.Resource{}
			for _, n := range pick(1 + rnd.Intn(4)) {
				upd[n] = kind.mk(n, rnd.Intn(3))
			}
			del := append(pick(rnd.Intn(3)), pick(1)[0])
			apply(func(c *LinearCache) error { return c.UpdateResources(maps.Clone(upd), del) })
		case op == 4:
			n, rev := pick(1)[0], rnd.Intn(3)
			apply(func(c *LinearCache) error { return c.UpdateResource(n, kind.mk(n, rev)) })
		case op == 5:
			n := pick(1)[0]
			apply(func(c *LinearCache) error { return c.DeleteResource(n) })
		case op == 6:
			set := map[string]types.Resource{}
			for _, n := range pick(5 + rnd.Intn(20)) {
				set[n] = kind.mk(n, rnd.Intn(3))
			}
			apply(func(c *LinearCache) error { return c.SetResources(maps.Clone(set)) })
		case op == 7:
			connect(rnd.Intn(2) == 0)
		case op == 8 && len(fs) > 0:
			// The client subscribes to a name: the server cancels the watch, and the subscription changes.
			i := rnd.Intn(len(fs))
			if fs[i].open {
				name := pick(1)[0]
				fs[i].cancel, rs[i].cancel = nopIfNil(fs[i].cancel), nopIfNil(rs[i].cancel)
				fs[i].cancel()
				rs[i].cancel()
				for _, s := range []*rearmStream{fs[i], rs[i]} {
					s.sub.UpdateResourceSubscriptions([]string{name}, nil)
					s.nonce++
					s.watch(t, &DeltaRequest{TypeUrl: s.c.typeURL, ResponseNonce: strconv.Itoa(s.nonce), ResourceNamesSubscribe: []string{name}})
				}
			}
		default:
		}
		compare(step)
	}
	for _, f := range fs {
		lazy += f.lazy
	}
	if limit != 0 {
		assert.NotZero(t, lazy, "seed %d: no response was built without copying the returned resources", seed)
	}
}

func nopIfNil(f func()) func() {
	if f == nil {
		return func() {}
	}
	return f
}

func newStampedStream(t *testing.T, c *LinearCache) *rearmStream {
	t.Helper()
	s := newRearmStream(t, c, true, nil)
	require.NotNil(t, s.receive(t))
	return s
}

func TestLinearWildcardChangeSinceReturned(t *testing.T) {
	mk := func(name string, rev int) types.Resource {
		return &endpoint.ClusterLoadAssignment{ClusterName: name, Endpoints: []*endpoint.LocalityLbEndpoints{{Priority: uint32(rev)}}}
	}
	c := NewLinearCache(resource.EndpointType, WithChangeLogLimit(8))
	require.NoError(t, c.UpdateResources(map[string]types.Resource{"a": mk("a", 0), "b": mk("b", 0)}, nil))
	s := newStampedStream(t, c)
	ack := &DeltaRequest{TypeUrl: resource.EndpointType, ResponseNonce: "1"}

	// Current with the cache: nothing to compare and nothing changed.
	c.mu.Lock()
	updated, removed, ok, err := c.computeChangeSinceReturned(ack, s.sub)
	c.mu.Unlock()
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Empty(t, updated)
	assert.Empty(t, removed)

	// Behind by two versions: only the names modified since are compared.
	require.NoError(t, c.UpdateResource("b", mk("b", 1)))
	require.NoError(t, c.UpdateResource("c", mk("c", 0)))
	require.NoError(t, c.DeleteResource("a"))
	c.mu.Lock()
	updated, removed, ok, err = c.computeChangeSinceReturned(ack, s.sub)
	c.mu.Unlock()
	require.NoError(t, err)
	assert.True(t, ok)
	assert.ElementsMatch(t, []string{"b", "c"}, updated)
	assert.Equal(t, []string{"a"}, removed)

	check := func(req *DeltaRequest, sub Subscription, want string) {
		t.Helper()
		c.mu.Lock()
		defer c.mu.Unlock()
		_, _, ok, err := c.computeChangeSinceReturned(req, sub)
		require.NoError(t, err)
		assert.False(t, ok, want)
	}
	check(&DeltaRequest{TypeUrl: resource.EndpointType}, s.sub, "the first request of a stream compares everything")
	check(&DeltaRequest{TypeUrl: resource.EndpointType, ResponseNonce: "1", ResourceNamesSubscribe: []string{"x"}}, s.sub, "a new subscription compares everything")
	check(&DeltaRequest{TypeUrl: resource.EndpointType, ResponseNonce: "1", ResourceNamesUnsubscribe: []string{"x"}}, s.sub, "an unsubscription compares everything")
	check(ack, stream.NewDeltaSubscription(nil, nil, nil, true), "a subscription without a returned snapshot compares everything")
	check(ack, plainSubscription{&s.sub}, "a subscription not tracking the snapshot compares everything")
	check(ack, stream.NewDeltaSubscription([]string{"a"}, nil, nil, false), "a subscription without wildcard compares everything")

	other := NewLinearCache(resource.EndpointType)
	otherStream := newStampedStream(t, other)
	check(ack, otherStream.sub, "a snapshot of another cache is ignored")

	// The log covers 8 names: a later update going past them is not covered for the old version.
	for i := range 5 {
		require.NoError(t, c.UpdateResources(map[string]types.Resource{fmt.Sprintf("n%d", i): mk("n", i), fmt.Sprintf("m%d", i): mk("m", i)}, nil))
	}
	check(ack, s.sub, "a client behind the log compares everything")
}

func TestLinearWildcardResponseReturnedResources(t *testing.T) {
	mk := func(name string) types.Resource { return &endpoint.ClusterLoadAssignment{ClusterName: name} }
	c := NewLinearCache(resource.EndpointType)
	require.NoError(t, c.UpdateResources(map[string]types.Resource{"a": mk("a"), "b": mk("b")}, nil))

	// The first response of a subscription holds its own map, as the subscription has no snapshot yet.
	sub := stream.NewDeltaSubscription(nil, nil, nil, true)
	w := make(chan DeltaResponse, 1)
	_, err := c.CreateDeltaWatch(&DeltaRequest{TypeUrl: resource.EndpointType}, sub, w)
	require.NoError(t, err)
	first := (<-w).(*RawDeltaResponse)
	assert.Nil(t, first.baseReturned)
	updated, removed, snapshot, ok := first.ReturnedResourcesChanges()
	require.True(t, ok)
	assert.Len(t, updated, 2)
	assert.Empty(t, removed)
	sub.ApplyReturnedResources(updated, removed, snapshot)

	// Later responses do not copy the map of the subscription.
	_, err = c.CreateDeltaWatch(&DeltaRequest{TypeUrl: resource.EndpointType, ResponseNonce: "1"}, sub, w)
	require.NoError(t, err)
	require.NoError(t, c.UpdateResources(map[string]types.Resource{"c": mk("c")}, []string{"a"}))
	second := (<-w).(*RawDeltaResponse)
	require.NotNil(t, second.baseReturned)
	assert.Nil(t, second.returnedResources)
	assert.Equal(t, map[string]string{"b": first.updated["b"], "c": second.updated["c"]}, second.GetReturnedResources())
}

// BenchmarkLinearWildcardCycle updates one resource of a large cache with several wildcard delta
// streams, and has each stream take its response and re-arm its watch.
func BenchmarkLinearWildcardCycle(b *testing.B) {
	const resources, streams = 100000, 8
	for _, tc := range []struct {
		name  string
		track bool
	}{{"copy-and-scan", false}, {"returned-snapshot", true}} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			c := NewLinearCache(resource.EndpointType)
			mk := func(i, rev int) types.Resource {
				return &endpoint.ClusterLoadAssignment{ClusterName: strconv.Itoa(i), Endpoints: []*endpoint.LocalityLbEndpoints{{Priority: uint32(rev)}}}
			}
			initial := make(map[string]types.Resource, resources)
			for i := range resources {
				initial[strconv.Itoa(i)] = mk(i, 0)
			}
			require.NoError(b, c.UpdateResources(initial, nil))
			ss := make([]*rearmStream, streams)
			for i := range ss {
				ss[i] = newRearmStream(b, c, tc.track, nil)
				require.NotNil(b, ss[i].receive(b))
				ss[i].rearm(b)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				require.NoError(b, c.UpdateResource(strconv.Itoa(i%resources), mk(i%resources, i+1)))
				for _, s := range ss {
					require.NotNil(b, s.receive(b))
					s.rearm(b)
				}
			}
		})
	}
}
