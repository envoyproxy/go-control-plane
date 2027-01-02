// Copyright 2018 Envoyproxy Authors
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
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	"github.com/envoyproxy/go-control-plane/pkg/log"
	rsrc "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/sotw/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/v3"
	"github.com/envoyproxy/go-control-plane/pkg/test/resource/v3"
)

type mockConfigWatcher struct {
	counts         map[string]int
	deltaCounts    map[string]int
	responses      map[string][]cache.Response
	deltaResources map[string]map[string]types.Resource
	watches        int
	deltaWatches   int
	// deltaResponseCtx, if set, is the context of the delta responses.
	deltaResponseCtx context.Context

	mu *sync.RWMutex
}

func (config *mockConfigWatcher) CreateWatch(req *discovery.DiscoveryRequest, _ cache.Subscription, out chan cache.Response) (func(), error) {
	typ := req.GetTypeUrl()
	config.counts[typ]++

	if strings.Contains(typ, nilType) {
		out <- nil
	}

	if len(config.responses[typ]) > 0 {
		out <- config.responses[typ][0]
		config.responses[typ] = config.responses[typ][1:]
	} else {
		config.watches++
		return func() {
			config.watches--
		}, nil
	}
	return nil, nil
}

func (config *mockConfigWatcher) Fetch(_ context.Context, req *discovery.DiscoveryRequest) (cache.Response, error) {
	typ := req.GetTypeUrl()
	if len(config.responses[typ]) > 0 {
		out := config.responses[typ][0]
		config.responses[typ] = config.responses[typ][1:]
		return out, nil
	}
	return nil, errors.New("missing")
}

func makeMockConfigWatcher() *mockConfigWatcher {
	return &mockConfigWatcher{
		counts:      make(map[string]int),
		deltaCounts: make(map[string]int),
		mu:          &sync.RWMutex{},
	}
}

type mockStream struct {
	t         *testing.T
	ctx       context.Context
	recv      chan *discovery.DiscoveryRequest
	sent      chan *discovery.DiscoveryResponse
	nonce     int
	sendError bool
	grpc.ServerStream
}

func (stream *mockStream) Context() context.Context {
	return stream.ctx
}

func (stream *mockStream) Send(resp *discovery.DiscoveryResponse) error {
	// check that nonce is monotonically incrementing
	stream.nonce++
	assert.Equal(stream.t, resp.GetNonce(), strconv.Itoa(stream.nonce))
	// check that version is set
	assert.NotEmpty(stream.t, resp.GetVersionInfo())
	// check resources are non-empty
	assert.NotEmpty(stream.t, resp.GetResources())
	// check that type URL matches in resources
	assert.NotEmpty(stream.t, resp.GetTypeUrl())

	for _, res := range resp.GetResources() {
		assert.Equal(stream.t, res.GetTypeUrl(), resp.GetTypeUrl())
	}

	stream.sent <- resp
	if stream.sendError {
		return errors.New("send error")
	}
	return nil
}

func (stream *mockStream) Recv() (*discovery.DiscoveryRequest, error) {
	req, more := <-stream.recv
	if !more {
		return nil, errors.New("empty")
	}
	return req, nil
}

func makeMockStream(t *testing.T) *mockStream {
	t.Helper()
	return &mockStream{
		t:    t,
		ctx:  t.Context(),
		sent: make(chan *discovery.DiscoveryResponse, 10),
		recv: make(chan *discovery.DiscoveryRequest, 10),
	}
}

const (
	clusterName         = "cluster0"
	routeName           = "route0"
	scopedRouteName     = "scopedRoute0"
	virtualHostName     = "virtualHost0"
	listenerName        = "listener0"
	scopedListenerName  = "scopedListener0"
	secretName          = "secret0"
	runtimeName         = "runtime0"
	extensionConfigName = "extensionConfig0"
)

var (
	node = &core.Node{
		Id:      "test-id",
		Cluster: "test-cluster",
	}
	endpoint           = resource.MakeEndpoint(clusterName, 8080)
	cluster            = resource.MakeCluster(resource.Ads, clusterName)
	route              = resource.MakeRouteConfig(routeName, clusterName)
	scopedRoute        = resource.MakeScopedRouteConfig(scopedRouteName, routeName, []string{"127.0.0.1"})
	virtualHost        = resource.MakeVirtualHost(virtualHostName, clusterName)
	httpListener       = resource.MakeRouteHTTPListener(resource.Ads, listenerName, 80, routeName)
	httpScopedListener = resource.MakeScopedRouteHTTPListener(resource.Ads, scopedListenerName, 80)
	secret             = resource.MakeSecrets(secretName, "test")[0]
	runtime            = resource.MakeRuntime(runtimeName)
	extensionConfig    = resource.MakeExtensionConfig(resource.Ads, extensionConfigName, routeName)
	opaque             = &core.Address{}
	opaqueType         = "unknown-type"
	nilType            = "nil-stream-type" // This type will force the close of the connection
	testTypes          = []string{
		rsrc.EndpointType,
		rsrc.ClusterType,
		rsrc.RouteType,
		rsrc.ScopedRouteType,
		rsrc.ListenerType,
		rsrc.SecretType,
		rsrc.RuntimeType,
		rsrc.ExtensionConfigType,
		opaqueType,
	}
)

func makeResponses() map[string][]cache.Response {
	testTypes := []struct {
		typeURL   string
		resources []types.Resource
	}{
		{
			typeURL:   rsrc.EndpointType,
			resources: []types.Resource{endpoint},
		},
		{
			typeURL:   rsrc.ClusterType,
			resources: []types.Resource{cluster},
		},
		{
			typeURL:   rsrc.RouteType,
			resources: []types.Resource{route},
		},
		{
			typeURL:   rsrc.ScopedRouteType,
			resources: []types.Resource{scopedRoute},
		},
		{
			typeURL:   rsrc.VirtualHostType,
			resources: []types.Resource{virtualHost},
		},
		{
			typeURL:   rsrc.ListenerType,
			resources: []types.Resource{httpListener, httpScopedListener},
		},
		{
			typeURL:   rsrc.SecretType,
			resources: []types.Resource{secret},
		},
		{
			typeURL:   rsrc.RuntimeType,
			resources: []types.Resource{runtime},
		},
		{
			typeURL:   rsrc.ExtensionConfigType,
			resources: []types.Resource{extensionConfig},
		},
		{
			typeURL:   opaqueType,
			resources: []types.Resource{opaque},
		},
	}

	responses := map[string][]cache.Response{}
	for i, res := range testTypes {
		resWithTTL := []types.ResourceWithTTL{}
		for _, r := range res.resources {
			resWithTTL = append(resWithTTL, types.ResourceWithTTL{Resource: r})
		}
		responses[res.typeURL] = []cache.Response{cache.NewTestRawResponse(
			&discovery.DiscoveryRequest{TypeUrl: res.typeURL},
			strconv.Itoa(i+1),
			resWithTTL,
		)}
	}
	return responses
}

func TestServerShutdown(t *testing.T) {
	for _, typ := range testTypes {
		t.Run(typ, func(t *testing.T) {
			config := makeMockConfigWatcher()
			config.responses = makeResponses()
			shutdown := make(chan bool)
			ctx, cancel := context.WithCancel(t.Context())
			s := server.NewServer(ctx, config, server.CallbackFuncs{}, sotw.WithLogger(log.NewTestLogger(t)))

			// make a request
			resp := makeMockStream(t)
			resp.recv <- &discovery.DiscoveryRequest{Node: node, TypeUrl: typ}
			go func(rType string) {
				var err error
				switch rType {
				case rsrc.EndpointType:
					err = s.StreamEndpoints(resp)
				case rsrc.ClusterType:
					err = s.StreamClusters(resp)
				case rsrc.RouteType:
					err = s.StreamRoutes(resp)
				case rsrc.ScopedRouteType:
					err = s.StreamScopedRoutes(resp)
				case rsrc.ListenerType:
					err = s.StreamListeners(resp)
				case rsrc.SecretType:
					err = s.StreamSecrets(resp)
				case rsrc.RuntimeType:
					err = s.StreamRuntime(resp)
				case rsrc.ExtensionConfigType:
					err = s.StreamExtensionConfigs(resp)
				case opaqueType:
					err = s.StreamAggregatedResources(resp)
				}
				assert.NoErrorf(t, err, "Stream() => got %v, want no error", err)
				shutdown <- true
			}(typ)

			go func() {
				defer cancel()
			}()

			select {
			case <-shutdown:
			case <-time.After(1 * time.Second):
				t.Fatalf("got no response")
			}
		})
	}
}

func TestResponseHandlers(t *testing.T) {
	for _, typ := range testTypes {
		t.Run(typ, func(t *testing.T) {
			done := make(chan struct{})
			ctx, cancel := context.WithCancel(t.Context())

			config := makeMockConfigWatcher()
			config.responses = makeResponses()
			s := server.NewServer(ctx, config, server.CallbackFuncs{}, sotw.WithLogger(log.NewTestLogger(t)))

			// make a request
			resp := makeMockStream(t)
			resp.recv <- &discovery.DiscoveryRequest{Node: node, TypeUrl: typ}

			go func(rType string) {
				var err error
				switch rType {
				case rsrc.EndpointType:
					err = s.StreamEndpoints(resp)
				case rsrc.ClusterType:
					err = s.StreamClusters(resp)
				case rsrc.RouteType:
					err = s.StreamRoutes(resp)
				case rsrc.ScopedRouteType:
					err = s.StreamScopedRoutes(resp)
				case rsrc.ListenerType:
					err = s.StreamListeners(resp)
				case rsrc.SecretType:
					err = s.StreamSecrets(resp)
				case rsrc.RuntimeType:
					err = s.StreamRuntime(resp)
				case rsrc.ExtensionConfigType:
					err = s.StreamExtensionConfigs(resp)
				case opaqueType:
					err = s.StreamAggregatedResources(resp)
				}
				require.NoError(t, err)
				close(done)
			}(typ)

			// check a response
			select {
			case <-resp.sent:
				close(resp.recv)
				want := map[string]int{typ: 1}
				assert.Truef(t, reflect.DeepEqual(want, config.counts), "watch counts => got %v, want %v", config.counts, want)
			case <-time.After(1 * time.Second):
				t.Fatalf("got no response")
			}

			cancel()
			<-done
		})
	}
}

func TestFetch(t *testing.T) {
	config := makeMockConfigWatcher()
	config.responses = makeResponses()

	requestCount := 0
	responseCount := 0
	callbackError := false

	cb := server.CallbackFuncs{
		StreamOpenFunc: func(context.Context, int64, string) error {
			if callbackError {
				return errors.New("stream open error")
			}
			return nil
		},
		FetchRequestFunc: func(context.Context, *discovery.DiscoveryRequest) error {
			if callbackError {
				return errors.New("fetch request error")
			}
			requestCount++
			return nil
		},
		FetchResponseFunc: func(*discovery.DiscoveryRequest, *discovery.DiscoveryResponse) {
			responseCount++
		},
	}

	s := server.NewServer(t.Context(), config, cb, sotw.WithLogger(log.NewTestLogger(t)))
	out, err := s.FetchEndpoints(t.Context(), &discovery.DiscoveryRequest{Node: node})
	assert.NotNil(t, out)
	require.NoError(t, err)

	out, err = s.FetchClusters(t.Context(), &discovery.DiscoveryRequest{Node: node})
	assert.NotNil(t, out)
	require.NoError(t, err)

	out, err = s.FetchRoutes(t.Context(), &discovery.DiscoveryRequest{Node: node})
	assert.NotNil(t, out)
	require.NoError(t, err)

	out, err = s.FetchListeners(t.Context(), &discovery.DiscoveryRequest{Node: node})
	assert.NotNil(t, out)
	require.NoError(t, err)

	out, err = s.FetchSecrets(t.Context(), &discovery.DiscoveryRequest{Node: node})
	assert.NotNil(t, out)
	require.NoError(t, err)

	out, err = s.FetchRuntime(t.Context(), &discovery.DiscoveryRequest{Node: node})
	assert.NotNil(t, out)
	require.NoError(t, err)

	// try again and expect empty results
	out, err = s.FetchEndpoints(t.Context(), &discovery.DiscoveryRequest{Node: node})
	assert.Nil(t, out)
	require.Error(t, err)

	out, err = s.FetchClusters(t.Context(), &discovery.DiscoveryRequest{Node: node})
	assert.Nil(t, out)
	require.Error(t, err)

	out, err = s.FetchRoutes(t.Context(), &discovery.DiscoveryRequest{Node: node})
	assert.Nil(t, out)
	require.Error(t, err)

	out, err = s.FetchListeners(t.Context(), &discovery.DiscoveryRequest{Node: node})
	assert.Nil(t, out)
	require.Error(t, err)

	// try empty requests: not valid in a real gRPC server
	out, err = s.FetchEndpoints(t.Context(), nil)
	assert.Nil(t, out)
	require.Error(t, err)

	out, err = s.FetchClusters(t.Context(), nil)
	assert.Nil(t, out)
	require.Error(t, err)

	out, err = s.FetchRoutes(t.Context(), nil)
	assert.Nil(t, out)
	require.Error(t, err)

	out, err = s.FetchListeners(t.Context(), nil)
	assert.Nil(t, out)
	require.Error(t, err)

	out, err = s.FetchSecrets(t.Context(), nil)
	assert.Nil(t, out)
	require.Error(t, err)

	out, err = s.FetchRuntime(t.Context(), nil)
	assert.Nil(t, out)
	require.Error(t, err)

	// send error from callback
	callbackError = true
	out, err = s.FetchEndpoints(t.Context(), nil)
	assert.Nil(t, out)
	require.Error(t, err)

	out, err = s.FetchClusters(t.Context(), nil)
	assert.Nil(t, out)
	require.Error(t, err)

	out, err = s.FetchRoutes(t.Context(), nil)
	assert.Nil(t, out)
	require.Error(t, err)

	out, err = s.FetchListeners(t.Context(), nil)
	assert.Nil(t, out)
	require.Error(t, err)

	// verify fetch callbacks
	assert.Equal(t, 10, requestCount)
	assert.Equal(t, 6, responseCount)
}

func TestSendError(t *testing.T) {
	for _, typ := range testTypes {
		t.Run(typ, func(t *testing.T) {
			config := makeMockConfigWatcher()
			config.responses = makeResponses()
			s := server.NewServer(t.Context(), config, server.CallbackFuncs{}, sotw.WithLogger(log.NewTestLogger(t)))

			// make a request
			resp := makeMockStream(t)
			resp.sendError = true
			resp.recv <- &discovery.DiscoveryRequest{
				Node:    node,
				TypeUrl: typ,
			}

			// check that response fails since send returns error
			err := s.StreamAggregatedResources(resp)
			require.Error(t, err)

			close(resp.recv)
		})
	}
}

func TestStaleNonce(t *testing.T) {
	for _, typ := range testTypes {
		t.Run(typ, func(t *testing.T) {
			config := makeMockConfigWatcher()
			config.responses = makeResponses()
			s := server.NewServer(t.Context(), config, server.CallbackFuncs{}, sotw.WithLogger(log.NewTestLogger(t)))

			resp := makeMockStream(t)
			resp.recv <- &discovery.DiscoveryRequest{
				Node:    node,
				TypeUrl: typ,
			}
			stop := make(chan struct{})
			go func() {
				err := s.StreamAggregatedResources(resp)
				require.NoError(t, err)
				// should be two watches called
				assert.True(t, reflect.DeepEqual(map[string]int{typ: 2}, config.counts), config.counts)
				close(stop)
			}()
			select {
			case res := <-resp.sent:
				// stale request
				resp.recv <- &discovery.DiscoveryRequest{
					Node:          node,
					TypeUrl:       typ,
					ResponseNonce: "xyz",
				}
				// fresh request
				resp.recv <- &discovery.DiscoveryRequest{
					VersionInfo:   res.VersionInfo,
					Node:          node,
					TypeUrl:       typ,
					ResponseNonce: res.Nonce,
				}
				close(resp.recv)
			case <-time.After(1 * time.Second):
				t.Fatalf("got %d messages on the stream, not 4", resp.nonce)
			}
			<-stop
		})
	}
}

func TestAggregatedHandlers(t *testing.T) {
	config := makeMockConfigWatcher()
	config.responses = makeResponses()
	resp := makeMockStream(t)

	resp.recv <- &discovery.DiscoveryRequest{
		Node:    node,
		TypeUrl: rsrc.ListenerType,
	}
	// Delta compress node
	resp.recv <- &discovery.DiscoveryRequest{
		TypeUrl: rsrc.ClusterType,
	}
	resp.recv <- &discovery.DiscoveryRequest{
		TypeUrl:       rsrc.EndpointType,
		ResourceNames: []string{clusterName},
	}
	resp.recv <- &discovery.DiscoveryRequest{
		TypeUrl:       rsrc.RouteType,
		ResourceNames: []string{routeName},
	}
	resp.recv <- &discovery.DiscoveryRequest{
		TypeUrl:       rsrc.ExtensionConfigType,
		ResourceNames: []string{extensionConfigName},
	}
	resp.recv <- &discovery.DiscoveryRequest{
		TypeUrl:       rsrc.ScopedRouteType,
		ResourceNames: []string{scopedRouteName},
	}
	resp.recv <- &discovery.DiscoveryRequest{
		TypeUrl:       rsrc.VirtualHostType,
		ResourceNames: []string{virtualHostName},
	}

	// We create the server with the optional ordered ADS flag so we guarantee resource
	// ordering over the stream.
	s := server.NewServer(t.Context(), config, server.CallbackFuncs{}, sotw.WithOrderedADS(), sotw.WithLogger(log.NewTestLogger(t)))
	go func() {
		err := s.StreamAggregatedResources(resp)
		require.NoError(t, err)
	}()

	count := 0
	expectedCount := 7
	for {
		select {
		case <-resp.sent:
			count++
			if count >= expectedCount {
				close(resp.recv)
				assert.True(t, reflect.DeepEqual(map[string]int{
					rsrc.EndpointType:        1,
					rsrc.ClusterType:         1,
					rsrc.RouteType:           1,
					rsrc.ScopedRouteType:     1,
					rsrc.VirtualHostType:     1,
					rsrc.ListenerType:        1,
					rsrc.ExtensionConfigType: 1,
				}, config.counts))

				// got all messages
				return
			}
		case <-time.After(1 * time.Second):
			t.Fatalf("got %d messages on the stream, not %d", count, expectedCount)
		}
	}
}

type staleSotwResponseWatcher struct {
	staleResponse cache.Response
	watchCount    int
}

func (config *staleSotwResponseWatcher) CreateWatch(_ *discovery.DiscoveryRequest, _ cache.Subscription, out chan cache.Response) (func(), error) {
	config.watchCount++
	if config.watchCount == 2 {
		out <- config.staleResponse
	}
	return func() {}, nil
}

func (config *staleSotwResponseWatcher) CreateDeltaWatch(_ *discovery.DeltaDiscoveryRequest, _ cache.Subscription, _ chan cache.DeltaResponse) (func(), error) {
	return func() {}, nil
}

func (config *staleSotwResponseWatcher) Fetch(context.Context, *discovery.DiscoveryRequest) (cache.Response, error) {
	return nil, errors.New("missing")
}

func TestAggregatedHandlersDropStaleResponseAfterUnsubscribe(t *testing.T) {
	secretResource, err := anypb.New(secret)
	require.NoError(t, err)

	initialReq := &discovery.DiscoveryRequest{
		Node:          node,
		TypeUrl:       rsrc.SecretType,
		ResourceNames: []string{secretName},
	}
	config := &staleSotwResponseWatcher{
		staleResponse: &cache.PassthroughResponse{
			Request: initialReq,
			DiscoveryResponse: &discovery.DiscoveryResponse{
				VersionInfo: "1",
				TypeUrl:     rsrc.SecretType,
				Resources:   []*anypb.Any{secretResource},
			},
			ReturnedResources: map[string]string{secretName: "1"},
		},
	}

	resp := makeMockStream(t)
	resp.recv <- initialReq
	resp.recv <- &discovery.DiscoveryRequest{
		Node:    node,
		TypeUrl: rsrc.SecretType,
	}
	close(resp.recv)

	s := server.NewServer(t.Context(), config, server.CallbackFuncs{}, sotw.WithOrderedADS(), sotw.WithLogger(log.NewTestLogger(t)))
	require.NoError(t, s.StreamAggregatedResources(resp))
	assert.Equal(t, 2, config.watchCount)
	assert.Empty(t, resp.sent)
}

func TestAggregateRequestType(t *testing.T) {
	config := makeMockConfigWatcher()
	s := server.NewServer(t.Context(), config, server.CallbackFuncs{}, sotw.WithLogger(log.NewTestLogger(t)))
	resp := makeMockStream(t)
	resp.recv <- &discovery.DiscoveryRequest{Node: node}
	err := s.StreamAggregatedResources(resp)
	require.Error(t, err)
}

func TestCancellations(t *testing.T) {
	config := makeMockConfigWatcher()
	resp := makeMockStream(t)
	for _, typ := range testTypes {
		resp.recv <- &discovery.DiscoveryRequest{
			Node:    node,
			TypeUrl: typ,
		}
	}
	close(resp.recv)
	s := server.NewServer(t.Context(), config, server.CallbackFuncs{}, sotw.WithLogger(log.NewTestLogger(t)))
	err := s.StreamAggregatedResources(resp)
	require.NoError(t, err)
	assert.Equal(t, 0, config.watches)
}

func TestOpaqueRequestsChannelMuxing(t *testing.T) {
	config := makeMockConfigWatcher()
	resp := makeMockStream(t)
	for i := range 10 {
		resp.recv <- &discovery.DiscoveryRequest{
			Node:    node,
			TypeUrl: fmt.Sprintf("%s%d", opaqueType, i%2),
			// each subsequent request is assumed to supercede the previous request
			ResourceNames: []string{strconv.Itoa(i)},
		}
	}
	close(resp.recv)
	s := server.NewServer(t.Context(), config, server.CallbackFuncs{}, sotw.WithLogger(log.NewTestLogger(t)))
	err := s.StreamAggregatedResources(resp)
	require.NoError(t, err)
	assert.Equal(t, 0, config.watches)
}

func TestNilPropagationOverResponseChannelShouldCloseTheStream(t *testing.T) {
	config := makeMockConfigWatcher()
	resp := makeMockStream(t)
	for i := range 10 {
		resp.recv <- &discovery.DiscoveryRequest{
			Node:    node,
			TypeUrl: nilType,
			// each subsequent request is assumed to supercede the previous request
			ResourceNames: []string{strconv.Itoa(i)},
		}
	}
	close(resp.recv)
	s := server.NewServer(t.Context(), config, server.CallbackFuncs{})
	err := s.StreamAggregatedResources(resp)
	require.Error(t, err)
	assert.Equal(t, 0, config.watches)
}

func TestCallbacksContext(t *testing.T) {
	for name, typeURL := range map[string]string{"xDS": rsrc.EndpointType, "ordered ADS": rsrc.AnyType} {
		t.Run(name, func(t *testing.T) {
			str := makeMockStream(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			str.ctx = ctx
			str.recv <- &discovery.DiscoveryRequest{Node: node, TypeUrl: rsrc.EndpointType}
			close(str.recv)

			var requestCtx, closedCtx context.Context
			s := server.NewServer(t.Context(), makeMockConfigWatcher(), server.CallbackFuncs{
				StreamRequestFunc: func(ctx context.Context, _ int64, _ *discovery.DiscoveryRequest) error {
					requestCtx = ctx
					return nil
				},
				StreamClosedFunc: func(ctx context.Context, _ int64, _ *core.Node) {
					closedCtx = ctx
				},
			}, sotw.WithOrderedADS())

			require.NoError(t, s.StreamHandler(str, typeURL))
			assert.Same(t, ctx, requestCtx)
			assert.Same(t, ctx, closedCtx)
		})
	}
}

func TestCallbackError(t *testing.T) {
	for _, typ := range testTypes {
		t.Run(typ, func(t *testing.T) {
			config := makeMockConfigWatcher()
			config.responses = makeResponses()

			s := server.NewServer(t.Context(), config, server.CallbackFuncs{
				StreamOpenFunc: func(context.Context, int64, string) error {
					return errors.New("stream open error")
				},
			})

			// make a request
			resp := makeMockStream(t)
			resp.recv <- &discovery.DiscoveryRequest{
				Node:    node,
				TypeUrl: typ,
			}

			// check that response fails since stream open returns error
			err := s.StreamAggregatedResources(resp)
			require.Error(t, err)

			close(resp.recv)
		})
	}
}
