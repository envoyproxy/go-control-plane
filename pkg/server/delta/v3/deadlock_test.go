package delta_test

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
	delta "github.com/envoyproxy/go-control-plane/pkg/server/delta/v3"
)

// lockedWatcher models the relevant behavior of the snapshot cache: watch creation and
// cancellation take the same mutex that a snapshot update holds while it writes responses
// to every watch channel.
type lockedWatcher struct {
	mu      sync.Mutex
	watches map[string]watchEntry
}

type watchEntry struct {
	req *discovery.DeltaDiscoveryRequest
	out chan cache.DeltaResponse
}

func (w *lockedWatcher) CreateWatch(*cache.Request, cache.Subscription, chan cache.Response) (func(), error) {
	return nil, nil
}

func (w *lockedWatcher) CreateDeltaWatch(req *cache.DeltaRequest, _ cache.Subscription, out chan cache.DeltaResponse) (func(), error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	typ := req.GetTypeUrl()
	w.watches[typ] = watchEntry{req: req, out: out}
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if e, ok := w.watches[typ]; ok && e.out == out {
			delete(w.watches, typ)
		}
	}, nil
}

func (w *lockedWatcher) Fetch(context.Context, *cache.Request) (cache.Response, error) {
	return nil, nil
}

func (w *lockedWatcher) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.watches)
}

type fakeDeltaStream struct {
	grpc.ServerStream
	ctx  context.Context
	recv chan *discovery.DeltaDiscoveryRequest
	sent chan *discovery.DeltaDiscoveryResponse
	// gate, when non-nil, blocks Send until closed to simulate a slow client.
	gate chan struct{}
}

func (s *fakeDeltaStream) Context() context.Context { return s.ctx }

func (s *fakeDeltaStream) Send(r *discovery.DeltaDiscoveryResponse) error {
	if s.gate != nil {
		<-s.gate
	}
	s.sent <- r
	return nil
}

func (s *fakeDeltaStream) Recv() (*discovery.DeltaDiscoveryRequest, error) {
	select {
	case r := <-s.recv:
		return r, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

// A snapshot update holding the cache lock must never block on a watch channel, regardless
// of how many resource types the stream watches. Previously all watches shared one channel
// sized for the built-in types, so a snapshot with more custom types than the buffer could
// fill it while the stream loop was waiting on the cache lock.
func TestDeltaManyCustomTypesDoNotDeadlock(t *testing.T) {
	const numTypes = 100

	ctx := t.Context()

	w := &lockedWatcher{watches: map[string]watchEntry{}}
	srv := delta.NewServer(ctx, w, nil)
	str := &fakeDeltaStream{
		ctx:  ctx,
		recv: make(chan *discovery.DeltaDiscoveryRequest),
		sent: make(chan *discovery.DeltaDiscoveryResponse, numTypes*2),
	}
	go func() { _ = srv.DeltaStreamHandler(str, resource.AnyType) }()

	typeURL := func(i int) string { return fmt.Sprintf("type.example.com/Custom%d", i) }
	request := func(i int) *discovery.DeltaDiscoveryRequest {
		return &discovery.DeltaDiscoveryRequest{TypeUrl: typeURL(i)}
	}

	for i := range numTypes {
		str.recv <- request(i)
	}
	require.Eventually(t, func() bool { return w.count() == numTypes }, 5*time.Second, 5*time.Millisecond)

	// Simulate SetSnapshot: take the cache lock, then write a response to every watch.
	w.mu.Lock()
	// A client request arrives concurrently; the stream loop blocks on the cache lock.
	go func() { str.recv <- request(0) }()
	time.Sleep(100 * time.Millisecond)

	filled := make(chan struct{})
	go func() {
		defer close(filled)
		for typ, e := range w.watches {
			e.out <- cache.NewTestRawDeltaResponse(e.req, "v1", nil, []string{typ}, nil)
		}
	}()
	select {
	case <-filled:
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock: writing watch responses blocked while the cache lock was held")
	}
	w.mu.Unlock()

	// Every other type must be delivered to the client. Type 0 raced with a re-request, so its
	// response may or may not be delivered and is not counted: otherwise it could stand in for a
	// missing one of the other types.
	seen := map[string]bool{}
	deadline := time.After(10 * time.Second)
	for len(seen) < numTypes-1 {
		select {
		case r := <-str.sent:
			if r.GetTypeUrl() != typeURL(0) {
				seen[r.GetTypeUrl()] = true
			}
		case <-deadline:
			t.Fatalf("only %d/%d responses delivered", len(seen), numTypes-1)
		}
	}
}

// customSnapshot is a ResourceSnapshot holding one resource for each of an arbitrary number of
// custom (non built-in) types, like the snapshots of control planes with their own resource types.
type customSnapshot struct {
	typeURLs []string
	versions map[string]string
	versionM map[string]map[string]string
	res      map[string]map[string]types.Resource
}

func newCustomSnapshot(version string, typeURLs []string) (*customSnapshot, error) {
	s := &customSnapshot{
		typeURLs: typeURLs,
		versions: map[string]string{},
		versionM: map[string]map[string]string{},
		res:      map[string]map[string]types.Resource{},
	}
	for _, typ := range typeURLs {
		r := &core.TypedExtensionConfig{Name: "res-" + typ}
		s.versions[typ] = version
		s.res[typ] = map[string]types.Resource{r.GetName(): r}
	}
	return s, s.ConstructVersionMap()
}

func (s *customSnapshot) GetVersion(typeURL string) string { return s.versions[typeURL] }

func (s *customSnapshot) GetResources(typeURL string) map[string]types.Resource {
	return s.res[typeURL]
}

func (s *customSnapshot) GetResourcesAndTTL(typeURL string) map[string]types.ResourceWithTTL {
	out := map[string]types.ResourceWithTTL{}
	for name, r := range s.res[typeURL] {
		out[name] = types.ResourceWithTTL{Resource: r}
	}
	return out
}

func (s *customSnapshot) ConstructVersionMap() error {
	for typ, resources := range s.res {
		m := map[string]string{}
		for name, r := range resources {
			b, err := cache.MarshalResource(r)
			if err != nil {
				return err
			}
			m[name] = cache.HashResource(b)
		}
		s.versionM[typ] = m
	}
	return nil
}

func (s *customSnapshot) GetVersionMap(typeURL string) map[string]string { return s.versionM[typeURL] }

// Same scenario as above with the real snapshot cache and a snapshot whose number of custom
// types exceeds the stream's channel buffer, for both delta xDS over ADS and cache ADS ordering.
func TestDeltaSnapshotCacheManyCustomTypes(t *testing.T) {
	const (
		numTypes = 100
		nodeID   = "node"
	)

	for _, ads := range []bool{false, true} {
		t.Run(fmt.Sprintf("ads=%t", ads), func(t *testing.T) {
			ctx := t.Context()

			sc := cache.NewSnapshotCache(ads, cache.IDHash{}, log.LoggerFuncs{})
			srv := delta.NewServer(ctx, sc, nil)
			str := &fakeDeltaStream{
				ctx:  ctx,
				recv: make(chan *discovery.DeltaDiscoveryRequest),
				sent: make(chan *discovery.DeltaDiscoveryResponse, numTypes*2),
				gate: make(chan struct{}),
			}
			go func() { _ = srv.DeltaStreamHandler(str, resource.AnyType) }()

			typeURLs := make([]string, numTypes)
			for i := range typeURLs {
				typeURLs[i] = fmt.Sprintf("type.example.com/Custom%d", i)
			}
			request := func(i int) *discovery.DeltaDiscoveryRequest {
				return &discovery.DeltaDiscoveryRequest{Node: &core.Node{Id: nodeID}, TypeUrl: typeURLs[i]}
			}

			// No snapshot yet: every request leaves a pending watch.
			for i := range typeURLs {
				str.recv <- request(i)
			}
			require.Eventually(t, func() bool {
				info := sc.GetStatusInfo(nodeID)
				return info != nil && info.GetNumDeltaWatches() == numTypes
			}, 5*time.Second, 5*time.Millisecond)

			snap, err := newCustomSnapshot("v1", typeURLs)
			require.NoError(t, err)

			// The client is slow: the stream loop is stuck sending the first response. SetSnapshot
			// holds the cache lock while answering every watch, so it must not block on the stream.
			setDone := make(chan error, 1)
			go func() { setDone <- sc.SetSnapshot(ctx, nodeID, snap) }()
			select {
			case err := <-setDone:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("deadlock: SetSnapshot blocked while the stream was busy")
			}

			// A client request arriving while responses are pending must not wedge the stream either.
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
		})
	}
}

// A watcher closing a watch channel signals that the watch failed: the stream ends with an error.
func TestDeltaClosedCustomWatchEndsStream(t *testing.T) {
	ctx := t.Context()
	w := &lockedWatcher{watches: map[string]watchEntry{}}
	srv := delta.NewServer(ctx, w, nil)
	str := &fakeDeltaStream{
		ctx:  ctx,
		recv: make(chan *discovery.DeltaDiscoveryRequest),
		sent: make(chan *discovery.DeltaDiscoveryResponse, 1),
	}
	result := make(chan error, 1)
	go func() { result <- srv.DeltaStreamHandler(str, resource.AnyType) }()

	str.recv <- &discovery.DeltaDiscoveryRequest{TypeUrl: "type.example.com/Custom"}
	require.Eventually(t, func() bool { return w.count() == 1 }, 5*time.Second, 5*time.Millisecond)

	w.mu.Lock()
	for _, e := range w.watches {
		close(e.out)
	}
	w.mu.Unlock()

	select {
	case err := <-result:
		require.Equal(t, codes.Unavailable, status.Code(err))
	case <-time.After(5 * time.Second):
		t.Fatal("stream still open after its watch failed")
	}
}
