package delta

import (
	"context"
	"io"
	"maps"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/durationpb"

	cluster "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	"github.com/envoyproxy/go-control-plane/pkg/log"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"
)

// testStream is a delta stream that records every response and never blocks on Send.
type testStream struct {
	grpc.ServerStream

	ctx    context.Context
	cancel context.CancelFunc
	reqs   chan *discovery.DeltaDiscoveryRequest

	mu   sync.Mutex
	sent []*discovery.DeltaDiscoveryResponse
}

var _ stream.DeltaStream = (*testStream)(nil)

func newTestStream() *testStream {
	ctx, cancel := context.WithCancel(context.Background())
	return &testStream{ctx: ctx, cancel: cancel, reqs: make(chan *discovery.DeltaDiscoveryRequest)}
}

func (s *testStream) Context() context.Context { return s.ctx }

func (s *testStream) Send(resp *discovery.DeltaDiscoveryResponse) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, resp)
	return nil
}

func (s *testStream) Recv() (*discovery.DeltaDiscoveryRequest, error) {
	select {
	case req := <-s.reqs:
		return req, nil
	case <-s.ctx.Done():
		return nil, io.EOF
	}
}

// request hands a request to the server.
func (s *testStream) request(tb testing.TB, req *discovery.DeltaDiscoveryRequest) {
	tb.Helper()
	select {
	case s.reqs <- req:
	case <-time.After(10 * time.Second):
		tb.Fatal("server did not receive the request")
	}
}

// sentFrom returns a copy of the responses from index i on.
func (s *testStream) sentFrom(i int) []*discovery.DeltaDiscoveryResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.sent[i:])
}

func (s *testStream) sentCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sent)
}

// serve runs the server on s and stops it when the test ends.
func serve(tb testing.TB, w cache.ConfigWatcher, s *testStream) {
	tb.Helper()
	done := make(chan error, 1)
	srv := NewServer(s.ctx, w, nil)
	go func() { done <- srv.DeltaStreamHandler(s, resource.ClusterType) }()
	tb.Cleanup(func() {
		// The server closes its response channel when the stream ends. Stop a watcher that sends
		// from its own goroutines first.
		if st, ok := w.(interface{ stopForwarding() }); ok {
			st.stopForwarding()
		}
		s.cancel()
		select {
		case err := <-done:
			require.NoError(tb, err)
		case <-time.After(10 * time.Second):
			tb.Error("server did not stop")
		}
	})
}

// testResponse is a cache.DeltaResponse with fixed contents. This package cannot set the
// unexported fields of cache.RawDeltaResponse.
type testResponse struct {
	req       *discovery.DeltaDiscoveryRequest
	resources map[string]string
	returned  map[string]string
}

var _ cache.DeltaResponse = (*testResponse)(nil)

func (r *testResponse) GetDeltaDiscoveryResponse() (*discovery.DeltaDiscoveryResponse, error) {
	resp := &discovery.DeltaDiscoveryResponse{TypeUrl: resource.ClusterType}
	for _, name := range slices.Sorted(maps.Keys(r.resources)) {
		resp.Resources = append(resp.Resources, &discovery.Resource{Name: name, Version: r.resources[name]})
	}
	return resp, nil
}

func (r *testResponse) GetDeltaRequest() *discovery.DeltaDiscoveryRequest { return r.req }
func (r *testResponse) GetSystemVersion() (string, error)                 { return "", nil }
func (r *testResponse) GetResponseVersion() string                        { return "" }
func (r *testResponse) GetNextVersionMap() map[string]string              { return r.returned }
func (r *testResponse) GetReturnedResources() map[string]string           { return r.returned }
func (r *testResponse) GetContext() context.Context                       { return context.Background() }

// lateWatcher is a cache.ConfigWatcher that scripts the sequence of
// TestLateResponseAppliedBeforeSubscriptionChange.
type lateWatcher struct {
	mu       sync.Mutex
	calls    int
	recorded chan map[string]string
}

var _ cache.ConfigWatcher = (*lateWatcher)(nil)

func (w *lateWatcher) CreateWatch(*cache.Request, cache.Subscription, chan cache.Response) (func(), error) {
	return nil, nil
}

func (w *lateWatcher) CreateDeltaWatch(req *cache.DeltaRequest, sub cache.Subscription, ch chan cache.DeltaResponse) (func(), error) {
	w.mu.Lock()
	call := w.calls
	w.calls++
	w.mu.Unlock()

	switch call {
	case 0:
		// The first request gets an immediate response.
		ch <- &testResponse{
			req:       req,
			resources: map[string]string{"a": "v1", "b": "v1"},
			returned:  map[string]string{"a": "v1", "b": "v1"},
		}
		return func() {}, nil
	case 1:
		// The cancel function of this watch delivers a response that was already in flight.
		// The watcher builds the response from the subscription that the watch received, and sets a to v2.
		returned := maps.Clone(sub.ReturnedResources())
		returned["a"] = "v2"
		var once sync.Once
		return func() {
			once.Do(func() {
				ch <- &testResponse{
					req:       req,
					resources: map[string]string{"a": "v2"},
					returned:  returned,
				}
			})
		}, nil
	default:
		// Like a real cache, respond at once when the client does not know a:v2.
		if sub.ReturnedResources()["a"] != "v2" {
			ch <- &testResponse{
				req:       req,
				resources: map[string]string{"a": "v2"},
				returned:  map[string]string{"a": "v2"},
			}
		}
		w.recorded <- maps.Clone(sub.ReturnedResources())
		return func() {}, nil
	}
}

func TestLateResponseAppliedBeforeSubscriptionChange(t *testing.T) {
	w := &lateWatcher{recorded: make(chan map[string]string, 3)}
	s := newTestStream()
	serve(t, w, s)

	// Subscribe to a and b. The watcher responds at once.
	s.request(t, &discovery.DeltaDiscoveryRequest{
		Node:                   &core.Node{Id: "node"},
		ResourceNamesSubscribe: []string{"a", "b"},
	})
	require.Eventually(t, func() bool { return s.sentCount() == 1 }, 5*time.Second, time.Millisecond)

	// Acknowledge the response. The watcher opens a watch.
	s.request(t, &discovery.DeltaDiscoveryRequest{ResponseNonce: "1"})

	// Unsubscribe from b. Canceling the open watch delivers a late response.
	s.request(t, &discovery.DeltaDiscoveryRequest{
		ResponseNonce:            "1",
		ResourceNamesUnsubscribe: []string{"b"},
	})

	// Acknowledge again. The watcher records the subscription that it receives.
	s.request(t, &discovery.DeltaDiscoveryRequest{ResponseNonce: "1"})

	// The first record is from the watch that the unsubscribe opened. The second is from the ACK.
	w.nextRecorded(t)
	recorded := w.nextRecorded(t)

	// The subscription holds the state of the late response, without the unsubscribed name.
	require.Equal(t, map[string]string{"a": "v2"}, recorded)

	// The server sent the late response before it handled the unsubscribe request.
	sent := s.sentFrom(0)
	require.Len(t, sent, 2)
	require.Equal(t, "a", sent[1].GetResources()[0].GetName())
	require.Equal(t, "v2", sent[1].GetResources()[0].GetVersion())

	// Send one more ACK. The server processes queued responses before it handles a request.
	// Thus, if an earlier watch sent a duplicate response, the stream has it after
	// this request.
	s.request(t, &discovery.DeltaDiscoveryRequest{ResponseNonce: "2"})
	w.nextRecorded(t)
	require.Equal(t, 2, s.sentCount(), "the ACK after the late response must not get a duplicate response")
}

func (w *lateWatcher) nextRecorded(tb testing.TB) map[string]string {
	tb.Helper()
	select {
	case r := <-w.recorded:
		return r
	case <-time.After(5 * time.Second):
		tb.Fatal("the watcher did not receive the subscription")
		return nil
	}
}

// watchRecord is the state that the server passed to CreateDeltaWatch.
type watchRecord struct {
	req      *discovery.DeltaDiscoveryRequest
	returned map[string]string
	// sent is the number of responses the server sent before the call.
	sent int
	// snapshot is the returned snapshot of the subscription. It is nil if the subscription
	// is not a cache.DeltaSubscription.
	snapshot any
}

// recordingWatcher wraps a ConfigWatcher and records each delta watch.
type recordingWatcher struct {
	cache.ConfigWatcher

	stream *testStream

	mu      sync.Mutex
	records []watchRecord
}

func (w *recordingWatcher) CreateDeltaWatch(req *cache.DeltaRequest, sub cache.Subscription, ch chan cache.DeltaResponse) (func(), error) {
	// The server goroutine calls this method and sends responses, so the count is exact.
	rec := watchRecord{
		req: &discovery.DeltaDiscoveryRequest{
			ResourceNamesSubscribe:   slices.Clone(req.GetResourceNamesSubscribe()),
			ResourceNamesUnsubscribe: slices.Clone(req.GetResourceNamesUnsubscribe()),
		},
		returned: maps.Clone(sub.ReturnedResources()),
		sent:     w.stream.sentCount(),
	}
	if ds, ok := sub.(cache.DeltaSubscription); ok {
		rec.snapshot = ds.ReturnedSnapshot()
	}
	w.mu.Lock()
	w.records = append(w.records, rec)
	w.mu.Unlock()
	return w.ConfigWatcher.CreateDeltaWatch(req, sub, ch)
}

func (w *recordingWatcher) snapshotRecords() []watchRecord {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.records)
}

func TestDeltaLateResponsesRaceWithSnapshotCache(t *testing.T) {
	const (
		numNames         = 50
		numUpdates       = 200
		numToggles       = 1000
		changesPerUpdate = 5
		nodeID           = "node"
	)

	newCluster := func(name string, generation int) types.Resource {
		return &cluster.Cluster{Name: name, ConnectTimeout: durationpb.New(time.Duration(generation+1) * time.Second)}
	}
	name := func(i int) string { return "c" + strconv.Itoa(i) }

	initial := make([]types.Resource, 0, numNames)
	for i := range numNames {
		initial = append(initial, newCluster(name(i), 0))
	}
	snap, err := cache.NewSnapshot("0", map[resource.Type][]types.Resource{resource.ClusterType: initial})
	require.NoError(t, err)

	ctx := t.Context()
	sc := cache.NewSnapshotCache(false, cache.IDHash{}, log.NewTestLogger(t))
	require.NoError(t, sc.SetSnapshot(ctx, nodeID, snap))

	s := newTestStream()
	w := &recordingWatcher{ConfigWatcher: sc, stream: s}
	serve(t, w, s)

	// The setter changes five clusters in each snapshot.
	setterDone := make(chan error, 1)
	go func() {
		current := snap
		for i := 1; i <= numUpdates; i++ {
			updates := make([]types.Resource, 0, changesPerUpdate)
			for k := range changesPerUpdate {
				updates = append(updates, newCluster(name((i*7+k)%numNames), i))
			}
			next, err := current.WithChanges(resource.ClusterType, strconv.Itoa(i), updates, nil)
			if err == nil {
				err = sc.SetSnapshot(ctx, nodeID, next)
			}
			if err != nil {
				setterDone <- err
				return
			}
			current = next
			// Spread the updates over the requests of the client.
			time.Sleep(time.Millisecond)
		}
		setterDone <- nil
	}()

	// The client toggles one subscription per request and acknowledges every response.
	requests := 0
	acked := 0
	subscribed := map[string]bool{}
	ack := func() {
		for _, resp := range s.sentFrom(acked) {
			s.request(t, &discovery.DeltaDiscoveryRequest{ResponseNonce: resp.GetNonce()})
			requests++
			acked++
		}
	}
	for i := range numToggles {
		req := &discovery.DeltaDiscoveryRequest{}
		n := name(i % numNames)
		if subscribed[n] {
			req.ResourceNamesUnsubscribe = []string{n}
		} else {
			req.ResourceNamesSubscribe = []string{n}
		}
		subscribed[n] = !subscribed[n]
		if i == 0 {
			req.Node = &core.Node{Id: nodeID}
		}
		s.request(t, req)
		requests++
		ack()
	}
	require.NoError(t, <-setterDone)

	// Wait until the server has handled every request.
	require.Eventually(t, func() bool { return len(w.snapshotRecords()) == requests }, 10*time.Second, time.Millisecond)

	// Replay the responses and the requests in the order the server handled them. At each watch,
	// the versions that the subscription holds for subscribed names must equal what the client knows.
	responses := s.sentFrom(0)
	known := map[string]string{}
	live := map[string]bool{}
	applied := 0
	for j, rec := range w.snapshotRecords() {
		for ; applied < rec.sent; applied++ {
			for _, r := range responses[applied].GetResources() {
				known[r.GetName()] = r.GetVersion()
			}
			for _, removed := range responses[applied].GetRemovedResources() {
				delete(known, removed)
			}
		}
		for _, n := range rec.req.GetResourceNamesSubscribe() {
			live[n] = true
		}
		for _, n := range rec.req.GetResourceNamesUnsubscribe() {
			delete(live, n)
			delete(known, n)
		}
		for n := range live {
			require.Equal(t, known[n], rec.returned[n], "request %d, resource %s", j, n)
		}
	}
}

// TestServerAppliesReturnedResources checks that the server records a response with
// ApplyReturnedResources. After the ACK, the subscription must have a returned snapshot.
func TestServerAppliesReturnedResources(t *testing.T) {
	const nodeID = "node"
	snap, err := cache.NewSnapshot("1", map[resource.Type][]types.Resource{
		resource.ClusterType: {&cluster.Cluster{Name: "a"}},
	})
	require.NoError(t, err)
	sc := cache.NewSnapshotCache(false, cache.IDHash{}, log.NewTestLogger(t))
	require.NoError(t, sc.SetSnapshot(t.Context(), nodeID, snap))

	s := newTestStream()
	w := &recordingWatcher{ConfigWatcher: sc, stream: s}
	serve(t, w, s)

	s.request(t, &discovery.DeltaDiscoveryRequest{Node: &core.Node{Id: nodeID}})
	require.Eventually(t, func() bool { return s.sentCount() == 1 }, 10*time.Second, time.Millisecond)
	s.request(t, &discovery.DeltaDiscoveryRequest{ResponseNonce: s.sentFrom(0)[0].GetNonce()})
	require.Eventually(t, func() bool { return len(w.snapshotRecords()) == 2 }, 10*time.Second, time.Millisecond)

	recorded := w.snapshotRecords()
	require.Nil(t, recorded[0].snapshot, "the first request has no returned snapshot")
	require.NotNil(t, recorded[1].snapshot, "the ACK must carry the returned snapshot of the response")
}

// forwardingWatcher is a cache.ConfigWatcher that wraps another one and forwards each response
// from its own goroutine. It holds the response of its second watch until the test closes gate.
type forwardingWatcher struct {
	cache.ConfigWatcher

	stream *testStream
	gate   chan struct{}

	mu    sync.Mutex
	calls int
	// sendMu makes the check of stopped and the send to the server one step.
	sendMu  sync.Mutex
	stopped bool
	// known holds a copy of the returned resources of the subscription for each call.
	known []map[string]string
}

var _ cache.ConfigWatcher = (*forwardingWatcher)(nil)

func (f *forwardingWatcher) CreateDeltaWatch(req *cache.DeltaRequest, sub cache.Subscription, ch chan cache.DeltaResponse) (func(), error) {
	f.mu.Lock()
	f.calls++
	call := f.calls
	f.known = append(f.known, maps.Clone(sub.ReturnedResources()))
	f.mu.Unlock()

	inner := make(chan cache.DeltaResponse, 1)
	cancel, err := f.ConfigWatcher.CreateDeltaWatch(req, sub, inner)
	go func() {
		select {
		case resp := <-inner:
			if call == 2 {
				select {
				case <-f.gate:
				case <-f.stream.ctx.Done():
					return
				}
			}
			f.sendMu.Lock()
			defer f.sendMu.Unlock()
			if f.stopped {
				return
			}
			select {
			case ch <- resp:
			case <-f.stream.ctx.Done():
			}
		case <-f.stream.ctx.Done():
		}
	}()
	return cancel, err
}

// stopForwarding stops all sends to the server. Call it before the stream ends, while the
// server still reads its response channel, so that a send in progress can complete.
func (f *forwardingWatcher) stopForwarding() {
	f.sendMu.Lock()
	defer f.sendMu.Unlock()
	f.stopped = true
}

// knownAt returns the returned resources that the subscription had at call n, counted from 1.
func (f *forwardingWatcher) knownAt(n int) map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.known[n-1]
}

func (f *forwardingWatcher) watchCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// TestLateResponseFromForwardingWatcherDoesNotApplyInPlace checks that the server does not
// update the returned resources in place from a response of a canceled watch. The forwarding
// watcher delivers such a response after the cancel function returns. Meanwhile, SetSnapshot
// reads the same returned resources through the new watch. Without the check of the request,
// the race detector reports a concurrent map access.
func TestLateResponseFromForwardingWatcherDoesNotApplyInPlace(t *testing.T) {
	newCluster := func(name string, generation int) types.Resource {
		return &cluster.Cluster{Name: name, ConnectTimeout: durationpb.New(time.Duration(generation+1) * time.Second)}
	}
	var clusters []types.Resource
	for i := range 200 {
		clusters = append(clusters, newCluster("c"+strconv.Itoa(i), 0))
	}
	first, err := cache.NewSnapshot("1", map[resource.Type][]types.Resource{resource.ClusterType: clusters})
	require.NoError(t, err)

	ctx := t.Context()
	sc := cache.NewSnapshotCache(false, cache.IDHash{}, log.NewTestLogger(t))
	require.NoError(t, sc.SetSnapshot(ctx, "n", first))

	s := newTestStream()
	f := &forwardingWatcher{ConfigWatcher: sc, stream: s, gate: make(chan struct{})}
	serve(t, f, s)
	eventually := func(cond func() bool) {
		t.Helper()
		require.Eventually(t, cond, 10*time.Second, time.Millisecond)
	}

	s.request(t, &discovery.DeltaDiscoveryRequest{Node: &core.Node{Id: "n"}})
	eventually(func() bool { return s.sentCount() == 1 })
	// The second watch is open, and the forwarder holds its response.
	s.request(t, &discovery.DeltaDiscoveryRequest{ResponseNonce: "1"})
	eventually(func() bool { return f.watchCount() == 2 && sc.GetStatusInfo("n").GetNumDeltaWatches() == 1 })

	second, err := first.WithChanges(resource.ClusterType, "2", []types.Resource{newCluster("c0", 1)}, nil)
	require.NoError(t, err)
	require.NoError(t, sc.SetSnapshot(ctx, "n", second))

	// The subscription change cancels the second watch. The cache answers the new watch at once.
	s.request(t, &discovery.DeltaDiscoveryRequest{ResourceNamesSubscribe: []string{"c1"}})
	eventually(func() bool { return s.sentCount() == 2 })
	s.request(t, &discovery.DeltaDiscoveryRequest{ResponseNonce: "2"})
	eventually(func() bool { return f.watchCount() == 4 && sc.GetStatusInfo("n").GetNumDeltaWatches() == 1 })

	// Release the late response while snapshot updates scan the open watch.
	done := make(chan struct{})
	go func() {
		defer close(done)
		current := second
		for i := 2; i < 400; i++ {
			next, err := current.WithChanges(resource.ClusterType, strconv.Itoa(i+1), nil, []string{"absent"})
			if err != nil {
				t.Errorf("with changes: %v", err)
				return
			}
			if err := sc.SetSnapshot(ctx, "n", next); err != nil {
				t.Errorf("set snapshot: %v", err)
				return
			}
			current = next
		}
	}()
	close(f.gate)
	<-done
	eventually(func() bool { return s.sentCount() >= 3 })
}

// TestLateResponseDoesNotBringBackUnsubscribedName checks the returned resources after a late
// response. The forwarder holds the response until after the client unsubscribes from b. The
// response does not send b. The subscription must hold the changes of the response, and must
// not hold b.
func TestLateResponseDoesNotBringBackUnsubscribedName(t *testing.T) {
	newCluster := func(name string, generation int) types.Resource {
		return &cluster.Cluster{Name: name, ConnectTimeout: durationpb.New(time.Duration(generation+1) * time.Second)}
	}
	first, err := cache.NewSnapshot("1", map[resource.Type][]types.Resource{
		resource.ClusterType: {newCluster("a", 0), newCluster("b", 0), newCluster("d", 0)},
	})
	require.NoError(t, err)
	second, err := first.WithChanges(resource.ClusterType, "2", []types.Resource{newCluster("a", 1)}, nil)
	require.NoError(t, err)
	third, err := second.WithChanges(resource.ClusterType, "3", []types.Resource{newCluster("a", 2)}, nil)
	require.NoError(t, err)

	ctx := t.Context()
	sc := cache.NewSnapshotCache(false, cache.IDHash{}, log.NewTestLogger(t))
	require.NoError(t, sc.SetSnapshot(ctx, "n", first))

	s := newTestStream()
	f := &forwardingWatcher{ConfigWatcher: sc, stream: s, gate: make(chan struct{})}
	serve(t, f, s)
	eventually := func(cond func() bool) {
		t.Helper()
		require.Eventually(t, cond, 10*time.Second, time.Millisecond)
	}
	versions := func(resp *discovery.DeltaDiscoveryResponse) map[string]string {
		m := map[string]string{}
		for _, r := range resp.GetResources() {
			m[r.GetName()] = r.GetVersion()
		}
		return m
	}

	// The first response has all three clusters.
	s.request(t, &discovery.DeltaDiscoveryRequest{
		Node:                   &core.Node{Id: "n"},
		ResourceNamesSubscribe: []string{"a", "b", "d"},
	})
	eventually(func() bool { return s.sentCount() == 1 })
	v1 := versions(s.sentFrom(0)[0])
	require.Len(t, v1, 3)

	// The second watch is open. The next snapshot makes a response, which the forwarder holds.
	s.request(t, &discovery.DeltaDiscoveryRequest{ResponseNonce: s.sentFrom(0)[0].GetNonce()})
	eventually(func() bool { return f.watchCount() == 2 && sc.GetStatusInfo("n").GetNumDeltaWatches() == 1 })
	require.NoError(t, sc.SetSnapshot(ctx, "n", second))
	eventually(func() bool { return sc.GetStatusInfo("n").GetNumDeltaWatches() == 0 })
	require.NoError(t, sc.SetSnapshot(ctx, "n", third))

	// The client unsubscribes from b. The cache answers at once with the third snapshot.
	s.request(t, &discovery.DeltaDiscoveryRequest{ResourceNamesUnsubscribe: []string{"b"}})
	eventually(func() bool { return s.sentCount() == 2 })
	s.request(t, &discovery.DeltaDiscoveryRequest{ResponseNonce: s.sentFrom(1)[0].GetNonce()})
	eventually(func() bool { return f.watchCount() == 4 })

	// Release the late response, which has the second version of a.
	close(f.gate)
	eventually(func() bool { return s.sentCount() == 3 })
	late := s.sentFrom(2)[0]
	v2 := versions(late)
	require.Contains(t, v2, "a")
	s.request(t, &discovery.DeltaDiscoveryRequest{ResponseNonce: late.GetNonce()})
	eventually(func() bool { return f.watchCount() == 5 })

	require.Equal(t, map[string]string{"a": v2["a"], "d": v1["d"]}, f.knownAt(5))
}
