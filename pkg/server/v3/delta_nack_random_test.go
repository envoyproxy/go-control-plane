package server_test

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// randomSeedsEnv names the environment variable that sets the number of seeds of
// TestDeltaNACKRandom.
const randomSeedsEnv = "DELTA_NACK_RANDOM_SEEDS"

var randomNames = []string{"a", "b", "c", "d", "e"}

// randomSeeds returns the number of seeds to run.
func randomSeeds(t *testing.T) int {
	t.Helper()
	if v := os.Getenv(randomSeedsEnv); v != "" {
		n, err := strconv.Atoi(v)
		require.NoError(t, err, randomSeedsEnv)
		return n
	}
	return 50
}

// TestDeltaNACKRandom drives the delta server and the Envoy-like client with a random
// sequence of snapshot changes, rejections, TTL expiries, requests without a nonce and
// slow answers. It checks three invariants:
//  1. The server never sends a body again at a version that the client rejected.
//  2. After the input stops, the client gets heartbeats for each resource that it holds.
//     After all names change and the client accepts, the client holds every name at the
//     current version and gets heartbeats for all of them.
//  3. The client holds each name that it requests and never rejected.
//
// Set DELTA_NACK_RANDOM_SEEDS to run more seeds.
func TestDeltaNACKRandom(t *testing.T) {
	t.Parallel()
	for seed := range randomSeeds(t) {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			runRandomSeed(t, uint64(seed))
		})
	}
}

func runRandomSeed(t *testing.T, seed uint64) {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, 1)) //nolint:gosec // A seeded generator makes a failing run repeatable.
	var trace []string
	step := func(format string, args ...any) { trace = append(trace, fmt.Sprintf(format, args...)) }
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("seed %d, steps:\n  %s", seed, strings.Join(trace, "\n  "))
		}
	})

	ttl := map[string]time.Duration{}
	ports := map[string]uint32{}
	for _, name := range randomNames {
		ttl[name] = time.Minute
		ports[name] = 1
	}
	version := 1
	// everRejected holds the names that the client was told to reject at some time. The
	// server can stop such a name for good.
	everRejected := map[string]bool{}
	c, client := startE2E(t, e2eSnapshot(t, "1", ports, ttl), randomNames...)
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		client.mu.Lock()
		defer client.mu.Unlock()
		t.Logf("the client holds %v and requests %v, noTTL %v", client.versions, client.subscribed, client.noTTL)
		for i, e := range client.events[max(0, len(client.events)-12):] {
			t.Logf("last event %d: heartbeat=%t nacked=%t bodies=%v versions=%.60v", i, e.heartbeat, e.nacked, e.bodies, e.versions)
		}
	})

	// removed holds the names that the snapshot does not have. touched holds the names
	// that the test removed or changed the TTL of.
	removed := map[string]bool{}
	touched := map[string]bool{}
	publish := func() {
		version++
		present := map[string]uint32{}
		for name, port := range ports {
			if !removed[name] {
				present[name] = port
			}
		}
		require.NoError(t, c.SetSnapshot(t.Context(), e2eNode, e2eSnapshot(t, strconv.Itoa(version), present, ttl)))
	}
	change := func(names ...string) {
		for _, name := range names {
			ports[name]++
		}
		step("change %v", names)
		publish()
	}

	// restart ends the stream of the client, and starts a new one. The new client holds the
	// versions of the old one, and tells the server in initial_resource_versions. It does
	// nothing if the client requests no name, because an empty list is a wildcard.
	var oldViolations []string
	restart := func() {
		client.mu.Lock()
		names := slices.Sorted(maps.Keys(client.subscribed))
		held := maps.Clone(client.versions)
		rejects := maps.Clone(client.reject)
		noTTL := maps.Clone(client.noTTL)
		delay := client.delay.Load()
		oldViolations = append(oldViolations, client.violations...)
		client.mu.Unlock()
		if len(names) == 0 {
			return
		}
		step("restart with %d held versions", len(held))
		client.stop()
		client = reconnectAs(t, c, held, rejects, noTTL, names...)
		client.delay.Store(delay)
	}

	for range 30 {
		name := randomNames[rng.IntN(len(randomNames))]
		switch n := rng.IntN(100); {
		case n < 40:
			change(name)
		case n < 55:
			reject := rng.IntN(2) == 0
			step("reject %s=%t", name, reject)
			everRejected[name] = everRejected[name] || reject
			client.setReject(name, reject)
		case n < 70:
			step("drop %s", name)
			client.drop(name)
		case n < 85:
			if rng.IntN(2) == 0 {
				step("unsubscribe %s", name)
				client.unsubscribe(name)
			} else {
				step("subscribe %s", name)
				client.subscribe(name)
			}
		case n < 92:
			d := time.Duration(rng.IntN(4)) * e2eInterval
			step("delay %v", d)
			client.delay.Store(int64(d))
		case n < 95:
			// The snapshot drops the name, or has it again.
			removed[name] = !removed[name]
			touched[name] = true
			step("remove %s=%t", name, removed[name])
			publish()
		case n < 97:
			restart()
		default:
			// The name gets a TTL, or loses it. The version of the resource changes.
			if _, ok := ttl[name]; ok {
				delete(ttl, name)
			} else {
				ttl[name] = time.Minute
			}
			touched[name] = true
			change(name)
		}
		time.Sleep(time.Duration(rng.IntN(int(e2eInterval) + 1)))
	}

	// The input stops. The snapshot has all names again, each with a TTL. The client
	// answers at once.
	var undo []string
	for name := range touched {
		removed[name] = false
		ttl[name] = time.Minute
		undo = append(undo, name)
	}
	if len(undo) > 0 {
		slices.Sort(undo)
		change(undo...)
	}
	step("settle")
	client.delay.Store(0)
	client.settle(t, 8)

	// Invariant 2, first part: the client gets heartbeats for each resource that it holds
	// with a TTL.
	// Under load, a late recovery can still change what the client holds. The check uses
	// the versions that the client holds at the time of each poll.
	client.mu.Lock()
	from := len(client.events)
	client.mu.Unlock()
	require.Eventually(t, func() bool {
		client.mu.Lock()
		defer client.mu.Unlock()
		for name, v := range client.versions {
			if client.noTTL[name] {
				// The held version has no TTL, so the name does not expire.
				continue
			}
			seen := slices.ContainsFunc(client.events[from:], func(e e2eEvent) bool {
				return e.heartbeat && !e.nacked && e.versions[name] == v
			})
			if !seen {
				return false
			}
		}
		return true
	}, 15*time.Second, e2eInterval, "the client holds a resource that gets no heartbeat")

	// Invariant 3: the client holds each name that it requests and never rejected. The
	// snapshot always has all names. A healthy name is not lost because it shared a
	// response with a name that the client rejects.
	require.Eventually(t, func() bool {
		client.mu.Lock()
		defer client.mu.Unlock()
		for _, name := range randomNames {
			if _, held := client.versions[name]; !held && client.subscribed[name] && !everRejected[name] {
				return false
			}
		}
		return true
	}, 15*time.Second, e2eInterval, "the client requests a healthy name and does not hold it")

	// Invariant 2, second part: after every name changes and the client accepts, the
	// client holds all names at the current version and gets heartbeats for all of them.
	step("accept all")
	for _, name := range randomNames {
		client.setReject(name, false)
	}
	client.subscribe(randomNames...)
	change(randomNames...)
	client.settle(t, 8)
	client.mu.Lock()
	from = len(client.events)
	client.mu.Unlock()
	beat := client.waitEvent(t, from, isHeartbeatOf(randomNames...))
	client.waitEvent(t, beat+1, isHeartbeatOf(randomNames...))

	client.mu.Lock()
	defer client.mu.Unlock()
	assert.Empty(t, append(oldViolations, client.violations...), "invariant 1")
	assert.Len(t, client.versions, len(randomNames), "the client holds every name")
	for _, e := range client.events[beat+1:] {
		assert.False(t, e.nacked && e.heartbeat, "the client rejects a heartbeat")
	}
}
