package server_test

import (
	"context"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	rsrc "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
)

// reconnect starts a second stream for a client that already holds versions.
func reconnect(t *testing.T, c cache.SnapshotCache, held map[string]string, subscribe ...string) *envoyLikeClient {
	t.Helper()
	return reconnectAs(t, c, held, nil, nil, subscribe...)
}

// reconnectAs is reconnect for a client that also keeps the reject flags and the TTL flags
// of an earlier client. The function sets them before the client starts.
func reconnectAs(t *testing.T, c cache.SnapshotCache, held map[string]string, reject, noTTL map[string]bool, subscribe ...string) *envoyLikeClient {
	t.Helper()
	streamCtx, stopStream := context.WithCancel(t.Context())
	st := startDeltaServer(streamCtx, t, c)
	client := &envoyLikeClient{st: st, stop: stopStream, versions: map[string]string{}, reject: map[string]bool{}, rejectedBodies: map[string]map[string]int{}, subscribed: map[string]bool{}}
	maps.Copy(client.versions, held)
	maps.Copy(client.reject, reject)
	if len(noTTL) > 0 {
		client.noTTL = maps.Clone(noTTL)
	}
	for _, n := range subscribe {
		client.subscribed[n] = true
	}
	var wg sync.WaitGroup
	wg.Go(func() { client.run(st.ctx) })
	t.Cleanup(func() { wg.Wait() })
	st.recv <- &discovery.DeltaDiscoveryRequest{Node: &core.Node{Id: e2eNode}, TypeUrl: rsrc.EndpointType, ResourceNamesSubscribe: subscribe, InitialResourceVersions: held}
	return client
}

// seen returns the index of the first event from index from that matches, or -1 if none
// matches within d.
func seen(c *envoyLikeClient, from int, d time.Duration, match func(e2eEvent) bool) int {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		ev := c.snapshotEvents()
		for i := from; i < len(ev); i++ {
			if match(ev[i]) {
				return i
			}
		}
		time.Sleep(time.Millisecond)
	}
	return -1
}

func dump(tb testing.TB, c *envoyLikeClient, from int) {
	tb.Helper()
	for i, e := range c.snapshotEvents()[from:] {
		if i > 40 {
			break
		}
		tb.Logf("event %d: hb=%t nacked=%t bodies=%v versions=%v", from+i, e.heartbeat, e.nacked, e.bodies, e.versions)
	}
}

// After a reconnect, the client holds versions that the new stream has not sent. A
// rejected update must not stop the heartbeats of the version that the client holds.
func TestDeltaReconnectRejectedUpdateKeepsHeartbeatsOfHeldVersion(t *testing.T) {
	ttl := map[string]time.Duration{"a": time.Minute, "b": time.Minute}
	c, first := startE2E(t, e2eSnapshot(t, "1", map[string]uint32{"a": 1, "b": 1}, ttl), "a", "b")
	v1 := first.snapshotEvents()[0].versions

	client := reconnect(t, c, v1, "a", "b")
	beat := client.waitEvent(t, 0, isHeartbeatOf("a", "b"))

	client.setReject("a", true)
	require.NoError(t, c.SetSnapshot(t.Context(), e2eNode, e2eSnapshot(t, "2", map[string]uint32{"a": 2, "b": 1}, ttl)))
	nack := client.waitEvent(t, beat+1, func(e e2eEvent) bool { return e.nacked && e.bodies["a"] })

	i := seen(client, nack+1, 100*e2eInterval, func(e e2eEvent) bool { return e.heartbeat && !e.nacked && e.versions["a"] == v1["a"] })
	if i < 0 {
		dump(t, client, nack)
		t.Fatalf("client holds a@v1 but gets no heartbeat for a in 100 intervals")
	}
}

// After a reconnect, a healthy name that expired and shared a rejected resend must get
// its body again.
func TestDeltaReconnectSharedRejectedResendSendsHealthyNameAgain(t *testing.T) {
	ttl := map[string]time.Duration{"a": time.Minute, "b": time.Minute}
	c, first := startE2E(t, e2eSnapshot(t, "1", map[string]uint32{"a": 1, "b": 1}, ttl), "a", "b")
	v1 := first.snapshotEvents()[0].versions

	client := reconnect(t, c, v1, "a", "b")
	beat := client.waitEvent(t, 0, isHeartbeatOf("a", "b"))

	client.setReject("a", true)
	client.drop("a", "b")
	shared := client.waitEvent(t, beat+1, func(e e2eEvent) bool { return e.nacked && e.bodies["a"] && e.bodies["b"] })
	i := seen(client, shared+1, 100*e2eInterval, func(e e2eEvent) bool { return !e.nacked && e.bodies["b"] })
	if i < 0 {
		dump(t, client, shared)
		t.Fatalf("b is healthy and requested, but the server never sends it again")
	}
}
