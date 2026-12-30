// Copyright 2025 Envoyproxy Authors
//
//   Licensed under the Apache License, Version 2.0 (the "License");
//   you may not use this file except in compliance with the License.
//   You may obtain a copy of the License at
//
//       http://www.apache.org/licenses/LICENSE-2.0
//
//   Unless required by applicable law or agreed to in writing, software
//   distributed under the License is distributed on an "AS IS" BASIS,
//   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
//   See the License for the specific language governing permissions and
//   limitations under the License.

package server_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	rsrc "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/v3"
)

// benchWatcher answers every CreateWatch immediately with a canned response
// for the requested type URL. Unlike mockConfigWatcher it never runs out of
// responses, so it can drive b.N round trips.
type benchWatcher struct {
	responses map[string]cache.Response
}

func (w *benchWatcher) CreateWatch(req *discovery.DiscoveryRequest, _ cache.Subscription, out chan cache.Response) (func(), error) {
	out <- w.responses[req.GetTypeUrl()]
	return func() {}, nil
}

func (w *benchWatcher) CreateDeltaWatch(*discovery.DeltaDiscoveryRequest, cache.Subscription, chan cache.DeltaResponse) (func(), error) {
	return nil, errors.New("delta is not supported by benchWatcher")
}

func (w *benchWatcher) Fetch(context.Context, *discovery.DiscoveryRequest) (cache.Response, error) {
	return nil, errors.New("fetch is not supported by benchWatcher")
}

// benchStream is a grpc.ServerStream whose Send and Recv are plain channel
// operations, so the benchmark measures the server loop and not test assertions.
type benchStream struct {
	ctx  context.Context
	recv chan *discovery.DiscoveryRequest
	sent chan *discovery.DiscoveryResponse
	grpc.ServerStream
}

func (s *benchStream) Context() context.Context { return s.ctx }

func (s *benchStream) Send(resp *discovery.DiscoveryResponse) error {
	select {
	case s.sent <- resp:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

func (s *benchStream) Recv() (*discovery.DiscoveryRequest, error) {
	select {
	case req, ok := <-s.recv:
		if !ok {
			return nil, errors.New("empty")
		}
		return req, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

// runSotwStreamBench starts one stream via serve, opens a watch for every type
// URL, then times b.N request -> response -> ACK round trips, cycling through
// typeURLs. Each request carries the nonce of the previous response for its
// type, otherwise the server ignores it as stale.
func runSotwStreamBench(b *testing.B, typeURLs []string, serve func(server.Server, *benchStream) error) {
	b.Helper()

	all := makeResponses()
	watcher := &benchWatcher{responses: make(map[string]cache.Response, len(typeURLs))}
	for _, typeURL := range typeURLs {
		watcher.responses[typeURL] = all[typeURL][0]
	}

	ctx, cancel := context.WithCancel(b.Context())
	defer cancel()

	stream := &benchStream{
		ctx:  ctx,
		recv: make(chan *discovery.DiscoveryRequest, 1),
		sent: make(chan *discovery.DiscoveryResponse, 1),
	}
	s := server.NewServer(ctx, watcher, server.CallbackFuncs{})

	done := make(chan error, 1)
	go func() { done <- serve(s, stream) }()

	nonces := make(map[string]string, len(typeURLs))
	roundTrip := func(typeURL string) {
		stream.recv <- &discovery.DiscoveryRequest{
			Node:          node,
			TypeUrl:       typeURL,
			VersionInfo:   "1",
			ResponseNonce: nonces[typeURL],
		}
		select {
		case resp := <-stream.sent:
			nonces[typeURL] = resp.GetNonce()
		case err := <-done:
			b.Fatalf("stream ended early: %v", err)
		}
	}

	// Open the watches outside the timed region.
	for _, typeURL := range typeURLs {
		roundTrip(typeURL)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		roundTrip(typeURLs[i%len(typeURLs)])
	}
	b.StopTimer()

	close(stream.recv)
	require.NoError(b, <-done)
}

func BenchmarkSotwStreamSingleType(b *testing.B) {
	runSotwStreamBench(b, []string{rsrc.ClusterType}, func(s server.Server, st *benchStream) error {
		return s.StreamClusters(st)
	})
}

func BenchmarkSotwStreamADSMultiType(b *testing.B) {
	typeURLs := []string{rsrc.ClusterType, rsrc.EndpointType, rsrc.ListenerType}
	runSotwStreamBench(b, typeURLs, func(s server.Server, st *benchStream) error {
		return s.StreamAggregatedResources(st)
	})
}
