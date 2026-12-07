package server_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	"github.com/envoyproxy/go-control-plane/pkg/log"
	rsrc "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/v3"
	"github.com/envoyproxy/go-control-plane/pkg/test/resource/v3"
)

// channelDeltaStream is a delta stream that hands every response to the test as it is.
type channelDeltaStream struct {
	grpc.ServerStream
	ctx  context.Context
	recv chan *discovery.DeltaDiscoveryRequest
	sent chan *discovery.DeltaDiscoveryResponse
}

func (s *channelDeltaStream) Context() context.Context { return s.ctx }

func (s *channelDeltaStream) Send(resp *discovery.DeltaDiscoveryResponse) error {
	select {
	case s.sent <- resp:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

func (s *channelDeltaStream) Recv() (*discovery.DeltaDiscoveryRequest, error) {
	select {
	case req := <-s.recv:
		return req, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

// startDeltaServer runs a delta endpoint server for the watcher on a channelDeltaStream.
// The server stops when parent ends or when the test ends. The cleanup checks that the
// server returns without an error.
func startDeltaServer(parent context.Context, tb testing.TB, watcher cache.Cache) *channelDeltaStream {
	tb.Helper()
	ctx, cancel := context.WithCancel(parent)
	st := &channelDeltaStream{
		ctx:  ctx,
		recv: make(chan *discovery.DeltaDiscoveryRequest, 8),
		sent: make(chan *discovery.DeltaDiscoveryResponse, 8),
	}
	s := server.NewServer(ctx, watcher, server.CallbackFuncs{})
	done := make(chan error, 1)
	go func() { done <- s.DeltaEndpoints(st) }()
	tb.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			// A client that stops its stream can make the server return the context error.
			if !errors.Is(err, context.Canceled) {
				assert.NoError(tb, err)
			}
		case <-time.After(5 * time.Second):
			tb.Error("the server did not stop")
		}
	})
	return st
}

func TestDeltaHeartbeatThroughServer(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	ttl := time.Minute
	c := cache.NewSnapshotCacheWithHeartbeating(ctx, false, cache.IDHash{}, log.NewTestLogger(t), 10*time.Millisecond)
	snapshot, err := cache.NewSnapshotWithTTLs("1", map[rsrc.Type][]types.ResourceWithTTL{
		rsrc.EndpointType: {
			{Resource: resource.MakeEndpoint("with-ttl", 1234), TTL: &ttl},
			{Resource: resource.MakeEndpoint("without-ttl", 1234)},
		},
	})
	require.NoError(t, err)
	require.NoError(t, c.SetSnapshot(ctx, "node", snapshot))

	st := startDeltaServer(ctx, t, c)

	receive := func() *discovery.DeltaDiscoveryResponse {
		t.Helper()
		select {
		case resp := <-st.sent:
			return resp
		case <-time.After(5 * time.Second):
			t.Fatal("no response from the server")
			return nil
		}
	}
	ack := func(resp *discovery.DeltaDiscoveryResponse) {
		st.recv <- &discovery.DeltaDiscoveryRequest{
			Node:          &core.Node{Id: "node"},
			TypeUrl:       rsrc.EndpointType,
			ResponseNonce: resp.GetNonce(),
		}
	}

	st.recv <- &discovery.DeltaDiscoveryRequest{Node: &core.Node{Id: "node"}, TypeUrl: rsrc.EndpointType}

	// The first response has both resources, with the TTL on one of them.
	first := receive()
	require.Len(t, first.GetResources(), 2)
	versions := map[string]string{}
	for _, r := range first.GetResources() {
		versions[r.GetName()] = r.GetVersion()
		assert.NotNil(t, r.GetResource())
		if r.GetName() == "with-ttl" {
			assert.Equal(t, ttl, r.GetTtl().AsDuration())
		} else {
			assert.Nil(t, r.GetTtl())
		}
	}

	// The client sends an ACK. The server opens a watch, and the cache sends a heartbeat.
	ack(first)
	heartbeat := receive()
	require.Len(t, heartbeat.GetResources(), 1)
	got := heartbeat.GetResources()[0]
	assert.Equal(t, "with-ttl", got.GetName())
	assert.Nil(t, got.GetResource())
	assert.Equal(t, versions["with-ttl"], got.GetVersion())
	assert.Equal(t, ttl, got.GetTtl().AsDuration())
	assert.Empty(t, heartbeat.GetRemovedResources())

	// The client sends an ACK for the heartbeat. The client still has the same versions,
	// so the client gets another heartbeat.
	ack(heartbeat)
	again := receive()
	require.Len(t, again.GetResources(), 1)
	assert.Nil(t, again.GetResources()[0].GetResource())
	assert.Equal(t, versions["with-ttl"], again.GetResources()[0].GetVersion())
}
