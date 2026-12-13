package sotw_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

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
	version  string
	res      map[string]map[string]types.ResourceWithTTL
	versions map[string]map[string]string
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

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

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
