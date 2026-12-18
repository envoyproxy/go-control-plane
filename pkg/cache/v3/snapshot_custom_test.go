// Copyright 2026 Envoyproxy Authors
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

package cache

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	cluster "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	listener "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/log"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"
)

const (
	// namedCustomType is a type go-control-plane has no slot for, whose messages
	// have a GetName method.
	namedCustomType = "type.googleapis.com/envoy.config.listener.v3.Filter"
	// unnamedCustomType is a type whose messages carry no name.
	unnamedCustomType = "type.googleapis.com/google.protobuf.StringValue"
)

func hashOf(t *testing.T, res types.Resource) string {
	t.Helper()
	marshaled, err := MarshalResource(res)
	require.NoError(t, err)
	return HashResource(marshaled)
}

func TestNewSnapshotWithCustomResourceType(t *testing.T) {
	require.Equal(t, types.UnknownType, GetResponseType(namedCustomType))

	c := &cluster.Cluster{Name: "c"}
	f := &listener.Filter{Name: "f"}
	snap, err := NewSnapshot("1", map[resource.Type][]types.Resource{
		resource.ClusterType: {c},
		namedCustomType:      {f},
	})
	require.NoError(t, err)
	require.NoError(t, snap.Consistent())

	assert.Equal(t, map[string]types.Resource{"f": f}, snap.GetResources(namedCustomType))
	assert.Equal(t, "1", snap.GetVersion(namedCustomType))
	assert.Equal(t, map[string]types.Resource{"c": c}, snap.GetResources(resource.ClusterType))
	assert.Same(t, c, snap.Resources[types.Cluster].Items["c"].Resource)
	assert.Empty(t, snap.GetResources(unnamedCustomType))
	assert.Empty(t, snap.GetVersion(unnamedCustomType))

	require.NoError(t, snap.ConstructVersionMap())
	assert.Equal(t, map[string]string{"f": hashOf(t, f)}, snap.GetVersionMap(namedCustomType))
	assert.Equal(t, map[string]string{"c": hashOf(t, c)}, snap.GetVersionMap(resource.ClusterType))
}

func TestNewSnapshotWithTTLsWithCustomResourceType(t *testing.T) {
	ttl := time.Second
	f := &listener.Filter{Name: "f"}
	snap, err := NewSnapshotWithTTLs("1", map[resource.Type][]types.ResourceWithTTL{
		namedCustomType: {{Resource: f, TTL: &ttl}},
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]types.ResourceWithTTL{"f": {Resource: f, TTL: &ttl}}, snap.GetResourcesAndTTL(namedCustomType))
	assert.Equal(t, "1", snap.GetVersion(namedCustomType))
}

func TestNewSnapshotFromResources(t *testing.T) {
	c := &cluster.Cluster{Name: "c"}
	x := wrapperspb.String("x")
	snap, err := NewSnapshotFromResources(map[resource.Type]Resources{
		resource.ClusterType: {Version: "c1", Items: map[string]types.ResourceWithTTL{"c": {Resource: c}}},
		unnamedCustomType:    {Version: "s7", Items: map[string]types.ResourceWithTTL{"x": {Resource: x}}},
	})
	require.NoError(t, err)

	// Each type keeps its own version, and names come from the map keys.
	assert.Equal(t, "c1", snap.GetVersion(resource.ClusterType))
	assert.Equal(t, "c1", snap.Resources[types.Cluster].Version)
	assert.Equal(t, "s7", snap.GetVersion(unnamedCustomType))
	assert.Equal(t, map[string]types.Resource{"x": x}, snap.GetResources(unnamedCustomType))

	require.NoError(t, snap.ConstructVersionMap())
	assert.Equal(t, map[string]string{"x": hashOf(t, x)}, snap.GetVersionMap(unnamedCustomType))
}

func TestNewSnapshotRejectsEmptyResourceType(t *testing.T) {
	_, err := NewSnapshot("1", map[resource.Type][]types.Resource{"": nil})
	require.Error(t, err)
	_, err = NewSnapshotWithTTLs("1", map[resource.Type][]types.ResourceWithTTL{"": nil})
	require.Error(t, err)
	_, err = NewSnapshotFromResources(map[resource.Type]Resources{"": {Version: "1"}})
	require.Error(t, err)
}

func TestNewSnapshotRejectsUnnamedCustomResources(t *testing.T) {
	x := wrapperspb.String("x")
	y := wrapperspb.String("y")

	// Without the check, both would be indexed under "" and one silently dropped.
	snap, err := NewSnapshot("1", map[resource.Type][]types.Resource{
		unnamedCustomType: {x, y},
	})
	require.ErrorContains(t, err, "GetName")
	assert.Nil(t, snap)

	snap, err = NewSnapshotWithTTLs("1", map[resource.Type][]types.ResourceWithTTL{
		unnamedCustomType: {{Resource: x}, {Resource: y}},
	})
	require.ErrorContains(t, err, "GetName")
	assert.Nil(t, snap)

	// The same messages are accepted when named explicitly.
	snap, err = NewSnapshotFromResources(map[resource.Type]Resources{
		unnamedCustomType: {Version: "1", Items: map[string]types.ResourceWithTTL{
			"x": {Resource: x},
			"y": {Resource: y},
		}},
	})
	require.NoError(t, err)
	assert.Len(t, snap.GetResources(unnamedCustomType), 2)
}

func customTypeSnapshot(t *testing.T, version string, items map[string]types.ResourceWithTTL) *Snapshot {
	t.Helper()
	snap, err := NewSnapshotFromResources(map[resource.Type]Resources{
		unnamedCustomType: {Version: version, Items: items},
	})
	require.NoError(t, err)
	return snap
}

func TestSnapshotCacheServesCustomResourceTypeSotw(t *testing.T) {
	const node = "node"
	c := NewSnapshotCache(true, IDHash{}, log.NewTestLogger(t))

	ttl := time.Minute
	x := wrapperspb.String("x")
	y := wrapperspb.String("y")
	require.NoError(t, c.SetSnapshot(context.Background(), node, customTypeSnapshot(t, "s1", map[string]types.ResourceWithTTL{
		"x": {Resource: x},
		"y": {Resource: y, TTL: &ttl},
	})))

	watch := make(chan Response, 1)
	_, err := c.CreateWatch(&discovery.DiscoveryRequest{
		Node:          &core.Node{Id: node},
		TypeUrl:       unnamedCustomType,
		ResourceNames: []string{"x", "y"},
	}, stream.NewSotwSubscription([]string{"x", "y"}, false), watch)
	require.NoError(t, err)

	var out Response
	select {
	case out = <-watch:
	case <-time.After(time.Second):
		t.Fatal("failed to receive response")
	}
	resp, err := out.GetDiscoveryResponse()
	require.NoError(t, err)
	assert.Equal(t, "s1", resp.GetVersionInfo())
	assert.Equal(t, unnamedCustomType, resp.GetTypeUrl())
	require.Len(t, resp.GetResources(), 2)

	got := map[string]proto.Message{}
	for _, r := range resp.GetResources() {
		if r.GetTypeUrl() == unnamedCustomType {
			msg := &wrapperspb.StringValue{}
			require.NoError(t, r.UnmarshalTo(msg))
			got["x"] = msg
			continue
		}
		// A resource with a TTL is wrapped, and the wrapper is named after its
		// key in the snapshot, since the message has no name of its own.
		wrapped := &discovery.Resource{}
		require.NoError(t, r.UnmarshalTo(wrapped))
		msg := &wrapperspb.StringValue{}
		require.NoError(t, wrapped.GetResource().UnmarshalTo(msg))
		got[wrapped.GetName()] = msg
	}
	assert.True(t, proto.Equal(x, got["x"]))
	assert.True(t, proto.Equal(y, got["y"]))
}

func TestSnapshotCacheServesCustomResourceTypeDelta(t *testing.T) {
	const node = "node"
	c := NewSnapshotCache(true, IDHash{}, log.NewTestLogger(t))

	x := wrapperspb.String("x")
	first := customTypeSnapshot(t, "s1", map[string]types.ResourceWithTTL{"x": {Resource: x}})
	require.NoError(t, c.SetSnapshot(context.Background(), node, first))

	watch := make(chan DeltaResponse, 1)
	_, err := c.CreateDeltaWatch(&discovery.DeltaDiscoveryRequest{
		Node:    &core.Node{Id: node},
		TypeUrl: unnamedCustomType,
	}, stream.NewDeltaSubscription(nil, nil, nil, true), watch)
	require.NoError(t, err)

	var out DeltaResponse
	select {
	case out = <-watch:
	case <-time.After(time.Second):
		t.Fatal("failed to receive delta response")
	}
	resp, err := out.GetDeltaDiscoveryResponse()
	require.NoError(t, err)
	require.Len(t, resp.GetResources(), 1)
	assert.Equal(t, "x", resp.GetResources()[0].GetName())
	assert.Equal(t, hashOf(t, x), resp.GetResources()[0].GetVersion())
	assert.Equal(t, map[string]string{"x": hashOf(t, x)}, out.GetReturnedResources())

	// Once x is gone from the snapshot, a client that has it gets it removed.
	second := customTypeSnapshot(t, "s2", nil)
	require.NoError(t, c.SetSnapshot(context.Background(), node, second))
	watch = make(chan DeltaResponse, 1)
	_, err = c.CreateDeltaWatch(&discovery.DeltaDiscoveryRequest{
		Node:    &core.Node{Id: node},
		TypeUrl: unnamedCustomType,
	}, stream.NewDeltaSubscription(nil, nil, map[string]string{"x": hashOf(t, x)}, true), watch)
	require.NoError(t, err)
	select {
	case out = <-watch:
	case <-time.After(time.Second):
		t.Fatal("failed to receive delta response")
	}
	resp, err = out.GetDeltaDiscoveryResponse()
	require.NoError(t, err)
	assert.Empty(t, resp.GetResources())
	assert.Equal(t, []string{"x"}, resp.GetRemovedResources())
}

func TestSetSnapshotInheritsVersionsOfCustomResourceTypes(t *testing.T) {
	const node = "node"
	c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t), WithReuseUnchangedResources())

	kept := wrapperspb.String("kept")
	first := customTypeSnapshot(t, "1", map[string]types.ResourceWithTTL{"kept": {Resource: kept}})
	require.NoError(t, c.SetSnapshot(context.Background(), node, first))
	require.NoError(t, first.ConstructVersionMap())
	firstVersion := first.GetVersionMap(unnamedCustomType)["kept"]

	// Modifying kept in place breaks the option's contract; it is done here only to
	// prove the next snapshot inherits kept's version instead of hashing it again.
	kept.Value = "mutated"
	added := wrapperspb.String("added")
	second := customTypeSnapshot(t, "2", map[string]types.ResourceWithTTL{"kept": {Resource: kept}, "added": {Resource: added}})
	require.NoError(t, c.SetSnapshot(context.Background(), node, second))
	require.NoError(t, second.ConstructVersionMap())

	assert.Equal(t, firstVersion, second.GetVersionMap(unnamedCustomType)["kept"])
	assert.Equal(t, hashOf(t, added), second.GetVersionMap(unnamedCustomType)["added"])
	assert.NotNil(t, second.getMarshaledResource(unnamedCustomType, "added"))
}
