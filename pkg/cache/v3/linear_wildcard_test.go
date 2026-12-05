package cache

import (
	"fmt"
	"maps"
	"math/rand"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cluster "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	endpoint "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"
)

// wcStream drives one stream like the servers do: on each response it applies the returned
// versions to the subscription and re-arms the watch.
type wcStream struct {
	delta bool
	sub   stream.Subscription
	req   *Request
	dreq  *DeltaRequest
	sotwC chan Response
	delC  chan DeltaResponse
}

func newWCStream(tb testing.TB, c *LinearCache, delta bool, subscribed []string, initial map[string]string, version string) *wcStream {
	tb.Helper()
	s := &wcStream{delta: delta}
	if delta {
		s.sub = stream.NewDeltaSubscription(subscribed, nil, initial, true)
		s.dreq = &DeltaRequest{TypeUrl: c.typeURL}
		if initial != nil || len(subscribed) > 0 {
			s.dreq.ResponseNonce = "reconnect"
		}
		s.delC = make(chan DeltaResponse, 1)
		_, err := c.CreateDeltaWatch(tb.Context(), s.dreq, s.sub, s.delC)
		if err != nil {
			panic(err)
		}
		return s
	}
	s.sub = stream.NewSotwSubscription(subscribed, true)
	s.req = &Request{TypeUrl: c.typeURL, ResourceNames: subscribed, VersionInfo: version}
	s.sotwC = make(chan Response, 1)
	_, err := c.CreateWatch(tb.Context(), s.req, s.sub, s.sotwC)
	if err != nil {
		panic(err)
	}
	return s
}

// pump delivers the available responses and returns a comparable description of each.
func (s *wcStream) pump(tb testing.TB, c *LinearCache) ([]string, error) {
	tb.Helper()
	var out []string
	for {
		if s.delta {
			select {
			case resp := <-s.delC:
				dr, err := resp.GetDeltaDiscoveryResponse()
				if err != nil {
					return nil, err
				}
				var names []string
				for _, r := range dr.GetResources() {
					names = append(names, r.GetName()+"@"+r.GetVersion())
				}
				removed := append([]string(nil), dr.GetRemovedResources()...)
				sort.Strings(names)
				sort.Strings(removed)
				out = append(out, fmt.Sprint(names, removed, dr.GetSystemVersionInfo(), resp.GetReturnedResources()))
				s.sub.SetReturnedResources(resp.GetReturnedResources())
				s.dreq = &DeltaRequest{TypeUrl: c.typeURL, ResponseNonce: "n"}
				s.delC = make(chan DeltaResponse, 1)
				if _, err := c.CreateDeltaWatch(tb.Context(), s.dreq, s.sub, s.delC); err != nil {
					return nil, err
				}
			default:
				return out, nil
			}
			continue
		}
		select {
		case resp := <-s.sotwC:
			dr, err := resp.GetDiscoveryResponse()
			if err != nil {
				return nil, err
			}
			var values []string
			for _, r := range dr.GetResources() {
				values = append(values, string(r.GetValue()))
			}
			sort.Strings(values)
			out = append(out, fmt.Sprint(values, dr.GetVersionInfo(), resp.GetReturnedResources()))
			updateFromSotwResponse(resp, &s.sub, s.req)
			s.req = &Request{TypeUrl: c.typeURL, ResourceNames: s.req.GetResourceNames(), VersionInfo: s.req.GetVersionInfo()}
			s.sotwC = make(chan Response, 1)
			if _, err := c.CreateWatch(tb.Context(), s.req, s.sub, s.sotwC); err != nil {
				return nil, err
			}
		default:
			return out, nil
		}
	}
}

// clearSynced makes the next update compare the whole cache for every wildcard watch.
func clearSynced(c *LinearCache) {
	for _, ww := range c.wildcardWatches {
		ww.synced = false
	}
}

func countSynced(c *LinearCache) int {
	n := 0
	for _, ww := range c.wildcardWatches {
		if ww.synced {
			n++
		}
	}
	return n
}

type wcKind struct {
	typeURL string
	mk      func(name string, rev int) types.Resource
}

func wcKinds() map[string]wcKind {
	return map[string]wcKind{
		// sotw replies only with what changed for this type
		"endpoint": {resource.EndpointType, func(name string, rev int) types.Resource {
			return &endpoint.ClusterLoadAssignment{ClusterName: name, Endpoints: []*endpoint.LocalityLbEndpoints{{Priority: uint32(rev)}}}
		}},
		// sotw has to reply with every resource for this type
		"cluster": {resource.ClusterType, func(name string, rev int) types.Resource {
			return &cluster.Cluster{Name: name, ConnectTimeout: nil, AltStatName: strconv.Itoa(rev)}
		}},
	}
}

// TestLinearWildcardIncrementalMatchesFullScan applies the same random operations to an incremental
// cache and a full-scan one, and requires identical responses.
func TestLinearWildcardIncrementalMatchesFullScan(t *testing.T) {
	const seeds = 4
	for name, kind := range wcKinds() {
		t.Run(name, func(t *testing.T) {
			for seed := int64(1); seed <= seeds; seed++ {
				runWildcardDifferential(t, kind, seed)
			}
		})
	}
}

func runWildcardDifferential(t *testing.T, kind wcKind, seed int64) {
	t.Helper()
	rnd := rand.New(rand.NewSource(seed)) //nolint:gosec // deterministic test data
	const pool, steps = 100, 120
	fast, ref := NewLinearCache(kind.typeURL), NewLinearCache(kind.typeURL)
	names := make([]string, pool)
	for i := range names {
		names[i] = fmt.Sprintf("r%03d", i)
	}
	pick := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = names[rnd.Intn(pool)]
		}
		return out
	}

	var fs, rs []*wcStream
	connect := func(delta bool, subscribed []string, stale bool) {
		var initial map[string]string
		var version string
		if stale {
			// a reconnecting client with outdated state
			initial = map[string]string{"ghost": "x"}
			for _, n := range pick(30) {
				initial[n] = "old"
			}
			version = "old"
		}
		clone := func(m map[string]string) map[string]string {
			if m == nil {
				return nil
			}
			return maps.Clone(m)
		}
		fs = append(fs, newWCStream(t, fast, delta, subscribed, clone(initial), version))
		rs = append(rs, newWCStream(t, ref, delta, subscribed, clone(initial), version))
	}
	compare := func(step string) {
		for i := range fs {
			got, err := fs[i].pump(t, fast)
			require.NoError(t, err)
			want, err := rs[i].pump(t, ref)
			require.NoError(t, err)
			require.Equal(t, want, got, "seed %d %s: stream %d responses differ", seed, step, i)
		}
	}

	seedRes := map[string]types.Resource{}
	for _, n := range pick(30) {
		seedRes[n] = kind.mk(n, 0)
	}
	for _, c := range []*LinearCache{fast, ref} {
		require.NoError(t, c.UpdateResources(seedRes, nil))
	}
	clearSynced(ref)
	connect(true, nil, false)
	connect(false, nil, false)
	connect(true, pick(8), false)
	connect(false, pick(8), false)
	compare("connect")

	for step := range steps {
		// The reference never has synced watches, so it compares the whole cache on every update.
		clearSynced(ref)
		switch op := rnd.Intn(10); {
		case op <= 3:
			upd := map[string]types.Resource{}
			for _, n := range pick(1 + rnd.Intn(5)) {
				upd[n] = kind.mk(n, rnd.Intn(3))
			}
			// a name both updated and deleted is listed twice
			del := append(pick(rnd.Intn(3)), pick(1)[0])
			for _, c := range []*LinearCache{fast, ref} {
				require.NoError(t, c.UpdateResources(upd, del))
			}
		case op == 4:
			n := names[rnd.Intn(pool)]
			rev := rnd.Intn(3)
			for _, c := range []*LinearCache{fast, ref} {
				require.NoError(t, c.UpdateResource(n, kind.mk(n, rev)))
			}
		case op == 5:
			n := names[rnd.Intn(pool)]
			for _, c := range []*LinearCache{fast, ref} {
				require.NoError(t, c.DeleteResource(n))
			}
		case op == 6:
			set := map[string]types.Resource{}
			for _, n := range pick(5 + rnd.Intn(30)) {
				set[n] = kind.mk(n, rnd.Intn(3))
			}
			for _, c := range []*LinearCache{fast, ref} {
				require.NoError(t, c.SetResources(maps.Clone(set)))
			}
		case op == 7:
			connect(rnd.Intn(2) == 0, nil, rnd.Intn(2) == 0)
		case op == 8:
			connect(rnd.Intn(2) == 0, pick(6), rnd.Intn(2) == 0)
		default:
			connect(true, nil, false)
		}
		compare(fmt.Sprintf("step %d", step))
	}

	// synced watches must hold the cache's versions
	for id, ww := range fast.wildcardWatches {
		if !ww.synced {
			continue
		}
		w := ww.watch
		sub := w.getSubscription()
		known := sub.ReturnedResources()
		assert.Len(t, known, len(fast.resources), "seed %d: synced watch %d diverged", seed, id)
		for name, res := range fast.resources {
			v, err := res.getVersion(w.useResourceVersion())
			require.NoError(t, err)
			assert.Equal(t, v, known[name], "seed %d: synced watch %d diverged on %s", seed, id, name)
		}
	}
	assert.NotZero(t, countSynced(fast), "seed %d: the incremental path was not exercised", seed)
}

func TestLinearWildcardIncrementalUnchangedAndStale(t *testing.T) {
	c := NewLinearCache(resource.EndpointType)
	mk := func(name string, rev int) types.Resource {
		return &endpoint.ClusterLoadAssignment{ClusterName: name, Endpoints: []*endpoint.LocalityLbEndpoints{{Priority: uint32(rev)}}}
	}
	require.NoError(t, c.UpdateResources(map[string]types.Resource{"a": mk("a", 0), "b": mk("b", 0)}, nil))

	// answered first, then synced
	s := newWCStream(t, c, true, nil, nil, "")
	got, err := s.pump(t, c)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, 1, countSynced(c))

	// identical content is not sent and the watch stays synced
	require.NoError(t, c.UpdateResources(map[string]types.Resource{"a": mk("a", 0)}, nil))
	got, err = s.pump(t, c)
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Equal(t, 1, countSynced(c))

	// only the change and the removal are sent
	require.NoError(t, c.UpdateResources(map[string]types.Resource{"b": mk("b", 1)}, []string{"a"}))
	got, err = s.pump(t, c)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Contains(t, got[0], "b@")
	assert.Contains(t, got[0], "[a]")

	// a stale reconnect is answered at once, and synced once it re-arms
	stale := newWCStream(t, c, true, nil, map[string]string{"b": "old", "gone": "x"}, "")
	got, err = stale.pump(t, c)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, 2, countSynced(c))
}

func TestLinearWildcardIncrementalCancelUntracks(t *testing.T) {
	c := NewLinearCache(resource.EndpointType)
	sub := stream.NewDeltaSubscription(nil, nil, map[string]string{}, true)
	w := make(chan DeltaResponse, 1)
	cancel, err := c.CreateDeltaWatch(t.Context(), &DeltaRequest{TypeUrl: resource.EndpointType, ResponseNonce: "n"}, sub, w)
	require.NoError(t, err)
	assert.Equal(t, 1, countSynced(c))
	cancel()
	assert.Zero(t, countSynced(c))
	assert.Zero(t, c.NumWildcardWatches())
}

// BenchmarkLinearWildcardUpdate changes one resource in a large cache with several wildcard delta
// watches. write-ns/op is the UpdateResources call alone.
func BenchmarkLinearWildcardUpdate(b *testing.B) {
	const resources, watches = 100000, 8
	for _, tc := range []struct {
		name string
		full bool
	}{{"full-scan", true}, {"incremental", false}} {
		b.Run(tc.name, func(b *testing.B) {
			c := NewLinearCache(resource.EndpointType)
			mk := func(i, rev int) types.Resource {
				return &endpoint.ClusterLoadAssignment{ClusterName: strconv.Itoa(i), Endpoints: []*endpoint.LocalityLbEndpoints{{Priority: uint32(rev)}}}
			}
			initial := make(map[string]types.Resource, resources)
			for i := range resources {
				initial[strconv.Itoa(i)] = mk(i, 0)
			}
			require.NoError(b, c.UpdateResources(initial, nil))
			ss := make([]*wcStream, watches)
			for i := range ss {
				ss[i] = newWCStream(b, c, true, nil, nil, "")
				_, err := ss[i].pump(b, c)
				require.NoError(b, err)
			}
			b.ResetTimer()
			var write time.Duration
			for i := 0; i < b.N; i++ {
				if tc.full {
					clearSynced(c)
				}
				start := time.Now()
				require.NoError(b, c.UpdateResources(map[string]types.Resource{strconv.Itoa(i % resources): mk(i%resources, i+1)}, nil))
				write += time.Since(start)
				for _, s := range ss {
					_, err := s.pump(b, c)
					require.NoError(b, err)
				}
			}
			b.ReportMetric(float64(write.Nanoseconds())/float64(b.N), "write-ns/op")
		})
	}
}

// A tracked wildcard watch which still has to drop unknown resources is not synced, so the next
// update must compare the whole cache and remove them from its returned versions.
func TestLinearWildcardNotSyncedWithUnknownResources(t *testing.T) {
	c := NewLinearCache(resource.EndpointType)
	sub := stream.NewSotwSubscription(nil, true)
	sub.SetReturnedResources(map[string]string{"ghost": "x"})
	// Not the initial request and nothing to send, as sotw cannot notify the removal of "ghost".
	req := &Request{TypeUrl: resource.EndpointType, VersionInfo: "0"}
	w := make(chan Response, 1)
	_, err := c.CreateWatch(t.Context(), req, sub, w)
	require.NoError(t, err)
	require.Equal(t, 1, c.NumWildcardWatches())
	assert.Zero(t, countSynced(c))

	require.NoError(t, c.UpdateResource("a", &endpoint.ClusterLoadAssignment{ClusterName: "a"}))
	select {
	case resp := <-w:
		assert.Contains(t, resp.GetReturnedResources(), "a")
		assert.NotContains(t, resp.GetReturnedResources(), "ghost")
	default:
		t.Fatal("no response")
	}
}

// If an update fails part way, the watches have not seen all its changes: the next update must not
// assume they only differ on the names it modifies.
func TestLinearWildcardNotSyncedAfterUpdateError(t *testing.T) {
	c := NewLinearCache(resource.EndpointType)
	mk := func(name string, rev int) types.Resource {
		return &endpoint.ClusterLoadAssignment{ClusterName: name, Endpoints: []*endpoint.LocalityLbEndpoints{{Priority: uint32(rev)}}}
	}
	require.NoError(t, c.UpdateResources(map[string]types.Resource{"a": mk("a", 0), "b": mk("b", 0)}, nil))
	s := newWCStream(t, c, true, nil, nil, "")
	_, err := s.pump(t, c)
	require.NoError(t, err)
	require.Equal(t, 1, countSynced(c))

	// "b" cannot be marshaled, so its version cannot be computed.
	bad := &endpoint.ClusterLoadAssignment{ClusterName: "bad\xff"}
	require.Error(t, c.UpdateResources(map[string]types.Resource{"a": mk("a", 1), "b": bad}, nil))

	require.NoError(t, c.UpdateResource("b", mk("b", 1)))
	got, err := s.pump(t, c)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Contains(t, got[0], "a@")
	assert.Contains(t, got[0], "b@")
}
