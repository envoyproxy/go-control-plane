package sotw_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	"github.com/envoyproxy/go-control-plane/pkg/log"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	sotw "github.com/envoyproxy/go-control-plane/pkg/server/sotw/v3"
)

type fakeStream struct {
	grpc.ServerStream
	ctx  context.Context
	recv chan *discovery.DiscoveryRequest
	sent chan *discovery.DiscoveryResponse
	// gate, when non-nil, blocks Send until closed to simulate a slow client.
	gate chan struct{}
}

func (s *fakeStream) Context() context.Context { return s.ctx }

func (s *fakeStream) Send(r *discovery.DiscoveryResponse) error {
	if s.gate != nil {
		<-s.gate
	}
	s.sent <- r
	return nil
}

func (s *fakeStream) Recv() (*discovery.DiscoveryRequest, error) {
	select {
	case r := <-s.recv:
		return r, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

// customSnapshot is a ResourceSnapshot with one resource for each of an arbitrary number of
// custom (non built-in) types, like the snapshots of control planes with their own resource types.
type customSnapshot struct {
	version string
	res     map[string]map[string]types.ResourceWithTTL
}

func newCustomSnapshot(version string, typeURLs []string) *customSnapshot {
	s := &customSnapshot{version: version, res: map[string]map[string]types.ResourceWithTTL{}}
	for _, typ := range typeURLs {
		r := &core.TypedExtensionConfig{Name: "res-" + typ}
		s.res[typ] = map[string]types.ResourceWithTTL{r.GetName(): {Resource: r}}
	}
	return s
}

func (s *customSnapshot) GetVersion(string) string { return s.version }

func (s *customSnapshot) GetResourcesAndTTL(typeURL string) map[string]types.ResourceWithTTL {
	return s.res[typeURL]
}

func (s *customSnapshot) GetResources(typeURL string) map[string]types.Resource {
	out := map[string]types.Resource{}
	for name, r := range s.res[typeURL] {
		out[name] = r.Resource
	}
	return out
}

func (s *customSnapshot) ConstructVersionMap() error { return nil }

func (s *customSnapshot) GetVersionMap(string) map[string]string { return nil }

// A snapshot update holds the cache lock while answering every watch of the stream, and the
// stream loop needs that lock to create or cancel watches. With more custom types than the
// ADS channel buffer, answering the watches must therefore never wait on the stream loop.
func TestSotwADSManyCustomTypes(t *testing.T) {
	const (
		numTypes = 100
		nodeID   = "node"
	)

	ctx := t.Context()

	sc := cache.NewSnapshotCache(true, cache.IDHash{}, log.LoggerFuncs{})
	srv := sotw.NewServer(ctx, sc, nil, sotw.WithOrderedADS())
	str := &fakeStream{
		ctx:  ctx,
		recv: make(chan *discovery.DiscoveryRequest),
		sent: make(chan *discovery.DiscoveryResponse, numTypes*2),
		gate: make(chan struct{}),
	}
	go func() { _ = srv.StreamHandler(str, resource.AnyType) }()

	typeURLs := make([]string, numTypes)
	for i := range typeURLs {
		typeURLs[i] = fmt.Sprintf("type.example.com/Custom%d", i)
	}
	request := func(i int) *discovery.DiscoveryRequest {
		return &discovery.DiscoveryRequest{Node: &core.Node{Id: nodeID}, TypeUrl: typeURLs[i]}
	}

	// No snapshot yet: every request leaves a pending watch.
	for i := range typeURLs {
		str.recv <- request(i)
	}
	require.Eventually(t, func() bool {
		info := sc.GetStatusInfo(nodeID)
		return info != nil && info.GetNumWatches() == numTypes
	}, 5*time.Second, 5*time.Millisecond)

	// The client is slow: the stream loop is stuck sending the first response.
	setDone := make(chan error, 1)
	go func() { setDone <- sc.SetSnapshot(ctx, nodeID, newCustomSnapshot("v1", typeURLs)) }()
	select {
	case err := <-setDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock: SetSnapshot blocked while the stream was busy")
	}

	// A client request arriving while responses are pending must not wedge the stream either.
	// It carries no nonce so it is ignored or re-answered, either way the loop must stay live.
	go func() { str.recv <- request(0) }()
	time.Sleep(50 * time.Millisecond)
	close(str.gate)

	seen := map[string]bool{}
	deadline := time.After(10 * time.Second)
	for len(seen) < numTypes {
		select {
		case r := <-str.sent:
			seen[r.GetTypeUrl()] = true
		case <-deadline:
			t.Fatalf("only %d/%d types delivered", len(seen), numTypes)
		}
	}
}

// persistentWatcher is a ConfigWatcher whose watches stay open and can be written to repeatedly.
// Like the snapshot cache, canceling a watch needs the same mutex that a writer holds while writing.
type persistentWatcher struct {
	mu      sync.Mutex
	out     chan cache.Response
	req     *discovery.DiscoveryRequest
	created chan struct{}
}

func (w *persistentWatcher) CreateWatch(req *cache.Request, _ cache.Subscription, out chan cache.Response) (func(), error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.out, w.req = out, req
	close(w.created)
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
	}, nil
}

func (w *persistentWatcher) CreateDeltaWatch(*cache.DeltaRequest, cache.Subscription, chan cache.DeltaResponse) (func(), error) {
	return nil, nil
}

// When the stream ends, the watches must be canceled while their drainers still run. Otherwise a
// persistent watcher can fill its watch channel while holding the lock that canceling needs.
func TestSotwADSShutdownWithPersistentCustomWatch(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	w := &persistentWatcher{created: make(chan struct{})}
	srv := sotw.NewServer(ctx, w, nil, sotw.WithOrderedADS())
	str := &fakeStream{
		ctx:  t.Context(),
		recv: make(chan *discovery.DiscoveryRequest),
		// Large enough for every response written below, so Send never blocks.
		sent: make(chan *discovery.DiscoveryResponse, 1000),
	}
	handlerDone := make(chan struct{})
	go func() {
		defer close(handlerDone)
		_ = srv.StreamHandler(str, resource.AnyType)
	}()

	str.recv <- &discovery.DiscoveryRequest{Node: &core.Node{Id: "node"}, TypeUrl: "type.example.com/Custom"}
	<-w.created

	// The watcher writes while holding its lock, and the stream ends in the meantime.
	w.mu.Lock()
	cancel()
	written := make(chan struct{})
	go func() {
		defer close(written)
		for range 200 {
			w.out <- &cache.RawResponse{Request: w.req}
			time.Sleep(time.Millisecond)
		}
	}()
	select {
	case <-written:
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock: the watch was no longer drained while the watcher held its lock")
	}
	w.mu.Unlock()

	select {
	case <-handlerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("stream did not shut down")
	}
}

// A watcher closing a watch channel signals that the watch failed: the stream ends with an error.
func TestSotwADSClosedCustomWatchEndsStream(t *testing.T) {
	ctx := t.Context()
	w := &persistentWatcher{created: make(chan struct{})}
	srv := sotw.NewServer(ctx, w, nil, sotw.WithOrderedADS())
	str := &fakeStream{
		ctx:  ctx,
		recv: make(chan *discovery.DiscoveryRequest),
		sent: make(chan *discovery.DiscoveryResponse, 1),
	}
	result := make(chan error, 1)
	go func() { result <- srv.StreamHandler(str, resource.AnyType) }()

	str.recv <- &discovery.DiscoveryRequest{Node: &core.Node{Id: "node"}, TypeUrl: "type.example.com/Custom"}
	<-w.created

	w.mu.Lock()
	close(w.out)
	w.mu.Unlock()

	select {
	case err := <-result:
		require.Equal(t, codes.Unavailable, status.Code(err))
	case <-time.After(5 * time.Second):
		t.Fatal("stream still open after its watch failed")
	}
}
