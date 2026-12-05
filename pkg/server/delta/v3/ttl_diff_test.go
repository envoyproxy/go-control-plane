package delta

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	rpcstatus "google.golang.org/genproto/googleapis/rpc/status"

	cluster "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	"github.com/envoyproxy/go-control-plane/pkg/log"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
)

// startTTLStream starts a delta server on a cache that sends heartbeats, with a cluster
// "a" that has a TTL. It sends the first request, waits for the response, and sends the
// ACK. It returns the stream and the watcher that records each watch.
func startTTLStream(t *testing.T) (*testStream, *recordingWatcher) {
	t.Helper()
	const nodeID = "node"
	ttl := time.Minute
	snap, err := cache.NewSnapshotWithTTLs("1", map[resource.Type][]types.ResourceWithTTL{
		resource.ClusterType: {{Resource: &cluster.Cluster{Name: "a"}, TTL: &ttl}},
	})
	require.NoError(t, err)
	sc := cache.NewSnapshotCacheWithHeartbeating(t.Context(), false, cache.IDHash{}, log.NewTestLogger(t), 5*time.Millisecond)
	require.NoError(t, sc.SetSnapshot(t.Context(), nodeID, snap))

	s := newTestStream()
	w := &recordingWatcher{ConfigWatcher: sc, stream: s}
	serve(t, w, s)

	s.request(t, &discovery.DeltaDiscoveryRequest{Node: &core.Node{Id: nodeID}})
	waitSent(t, s, 1)
	require.NotNil(t, s.sentFrom(0)[0].GetResources()[0].GetResource(), "the first response has a body")
	s.request(t, &discovery.DeltaDiscoveryRequest{ResponseNonce: s.sentFrom(0)[0].GetNonce()})
	waitWatches(t, w, 2)
	return s, w
}

func waitSent(t *testing.T, s *testStream, n int) {
	t.Helper()
	require.Eventually(t, func() bool { return s.sentCount() >= n }, 10*time.Second, time.Millisecond, "response %d", n)
}

func waitWatches(t *testing.T, w *recordingWatcher, n int) {
	t.Helper()
	require.Eventually(t, func() bool { return len(w.snapshotRecords()) >= n }, 10*time.Second, time.Millisecond, "watch %d", n)
}

// TestHeartbeatKeepsReturnedSnapshot checks that an accepted heartbeat does not change the
// returned snapshot of the subscription. A heartbeat changes no returned version, so the
// snapshot still describes the returned versions. If the server clears the snapshot, the
// next update needs a full comparison. The server must not replace the snapshot either,
// because the heartbeat has no snapshot.
func TestHeartbeatKeepsReturnedSnapshot(t *testing.T) {
	s, w := startTTLStream(t)
	atFirstAck := w.snapshotRecords()[1].snapshot
	require.NotNil(t, atFirstAck)

	waitSent(t, s, 2)
	beat := s.sentFrom(1)[0]
	require.Nil(t, beat.GetResources()[0].GetResource(), "the second response is a heartbeat")
	s.request(t, &discovery.DeltaDiscoveryRequest{ResponseNonce: beat.GetNonce()})
	waitWatches(t, w, 3)

	assert.Equal(t, atFirstAck, w.snapshotRecords()[2].snapshot)
}

// TestRejectedHeartbeatClearsReturnedSnapshot checks that the reset of the returned
// versions after a rejected heartbeat clears the returned snapshot, and that the cache
// then sends the reset name with its body.
func TestRejectedHeartbeatClearsReturnedSnapshot(t *testing.T) {
	s, w := startTTLStream(t)
	waitSent(t, s, 2)
	beat := s.sentFrom(1)[0]
	require.Nil(t, beat.GetResources()[0].GetResource(), "the second response is a heartbeat")

	s.request(t, &discovery.DeltaDiscoveryRequest{
		ResponseNonce: beat.GetNonce(),
		ErrorDetail:   &rpcstatus.Status{Code: 3, Message: "expired"},
	})
	waitWatches(t, w, 3)
	assert.Nil(t, w.snapshotRecords()[2].snapshot, "the reset of a returned version clears the snapshot")
	assert.Equal(t, map[string]string{"a": ""}, w.snapshotRecords()[2].returned)

	waitSent(t, s, 3)
	resend := s.sentFrom(2)[0]
	require.Len(t, resend.GetResources(), 1)
	assert.NotNil(t, resend.GetResources()[0].GetResource(), "the cache sends the name again, with its body")
}

// TestResubscribeClearsReturnedSnapshot checks that a request that subscribes again to a
// name that the client holds clears the returned snapshot, and that the cache sends the
// name with its body.
func TestResubscribeClearsReturnedSnapshot(t *testing.T) {
	s, w := startTTLStream(t)
	atFirstAck := w.snapshotRecords()[1].snapshot
	require.NotNil(t, atFirstAck)

	s.request(t, &discovery.DeltaDiscoveryRequest{ResourceNamesSubscribe: []string{"a"}})
	waitWatches(t, w, 3)
	assert.Nil(t, w.snapshotRecords()[2].snapshot)
	assert.Equal(t, map[string]string{"a": ""}, w.snapshotRecords()[2].returned)

	// A heartbeat can come before the resend, so look for the first response with a body.
	require.Eventually(t, func() bool {
		for _, r := range s.sentFrom(1) {
			if len(r.GetResources()) == 1 && r.GetResources()[0].GetResource() != nil {
				return true
			}
		}
		return false
	}, 10*time.Second, time.Millisecond, "the cache sends a again, with its body")
}
