package cache_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	"github.com/envoyproxy/go-control-plane/pkg/log"
	rsrc "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"
	"github.com/envoyproxy/go-control-plane/pkg/test/resource/v3"
)

// versionedSnapshot is a custom ResourceSnapshot with its own delta versions.
type versionedSnapshot struct {
	*cache.Snapshot
	versions map[string]map[string]string
}

func (s versionedSnapshot) GetVersionMap(typeURL string) map[string]string {
	return s.versions[typeURL]
}

func TestDeltaResponseSendsSnapshotVersions(t *testing.T) {
	inner, err := cache.NewSnapshot("1", map[rsrc.Type][]types.Resource{
		rsrc.ClusterType: {resource.MakeCluster(resource.Ads, clusterName)},
	})
	require.NoError(t, err)
	snapshot := versionedSnapshot{
		Snapshot: inner,
		versions: map[string]map[string]string{rsrc.ClusterType: {clusterName: "custom-1"}},
	}
	c := cache.NewSnapshotCache(false, group{}, log.NewTestLogger(t))
	require.NoError(t, c.SetSnapshot(context.Background(), key, snapshot))
	req := &discovery.DeltaDiscoveryRequest{Node: &core.Node{Id: key}, TypeUrl: rsrc.ClusterType}

	watch := make(chan cache.DeltaResponse, 1)
	_, err = c.CreateDeltaWatch(req, stream.NewDeltaSubscription([]string{clusterName}, nil, nil, false), watch)
	require.NoError(t, err)
	require.Len(t, watch, 1)
	wire, err := (<-watch).GetDeltaDiscoveryResponse()
	require.NoError(t, err)
	require.Len(t, wire.GetResources(), 1)
	assert.Equal(t, "custom-1", wire.GetResources()[0].GetVersion())

	// The client reconnects and reports the version it received. The resource
	// has not changed, so the cache must not send it again.
	reconnect := make(chan cache.DeltaResponse, 1)
	cancel, err := c.CreateDeltaWatch(req, stream.NewDeltaSubscription([]string{clusterName}, nil,
		map[string]string{clusterName: wire.GetResources()[0].GetVersion()}, false), reconnect)
	require.NoError(t, err)
	require.NotNil(t, cancel)
	defer cancel()
	assert.Empty(t, reconnect)
}
