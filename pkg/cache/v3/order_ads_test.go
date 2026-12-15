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

package cache_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	"github.com/envoyproxy/go-control-plane/pkg/log"
	rsrc "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
)

// TestOrderedADSRespondsFilterChainBeforeRoute checks the order SetSnapshot replies to
// open watches in when the cache runs in ADS mode. A filter chain distributed through
// FCDS names the route configuration its HTTP connection manager uses, the same way a
// chain inlined in a listener does, so it has to reach the client before that route.
func TestOrderedADSRespondsFilterChainBeforeRoute(t *testing.T) {
	c := cache.NewSnapshotCache(true, group{}, log.NewTestLogger(t))

	// Every watch shares one channel, so the order responses arrive in is the order
	// SetSnapshot sent them. The watches are opened in reverse of the expected order
	// so that a reply order matching the snapshot or the request sequence fails.
	responses := make(chan cache.Response, 4)
	for _, typ := range []string{rsrc.RouteType, rsrc.ExtensionConfigType, rsrc.FilterChainType, rsrc.ListenerType} {
		req := &discovery.DiscoveryRequest{TypeUrl: typ}
		_, err := c.CreateWatch(req, subFromRequest(req), responses)
		require.NoError(t, err)
	}

	snapshot, err := cache.NewSnapshot(fixture.version, map[rsrc.Type][]types.Resource{
		rsrc.ListenerType:        {testListener},
		rsrc.FilterChainType:     {testFilterChain},
		rsrc.ExtensionConfigType: {testExtensionConfig},
		rsrc.RouteType:           {testRoute},
	})
	require.NoError(t, err)
	require.NoError(t, c.SetSnapshot(t.Context(), key, snapshot))

	got := make([]string, 0, 4)
	for range 4 {
		select {
		case out := <-responses:
			got = append(got, out.GetRequest().GetTypeUrl())
		case <-time.After(time.Second):
			t.Fatalf("received only %d of 4 responses: %v", len(got), got)
		}
	}

	assert.Equal(t, []string{
		rsrc.ListenerType,
		rsrc.FilterChainType,
		rsrc.ExtensionConfigType,
		rsrc.RouteType,
	}, got)
}
