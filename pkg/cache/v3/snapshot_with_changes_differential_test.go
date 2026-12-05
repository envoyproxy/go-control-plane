package cache

import (
	"context"
	"encoding/hex"
	"fmt"
	"maps"
	"math/rand"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	rpcstatus "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/wrapperspb"

	cluster "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpoint "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/log"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"
)

// deltaOutcome is what a delta client observed in one response.
type deltaOutcome struct {
	system   string
	updated  map[string]string // Name to version.
	encoded  map[string]string // Name to the encoded resource, in hex.
	removed  []string
	returned map[string]string
}

// plainSubscription hides the methods of stream.Subscription that are not in the
// Subscription interface. The cache cannot see ReturnedSnapshot of such a subscription.
type plainSubscription struct {
	Subscription
}

// deltaTestClient is a delta xDS client for one type on one node. Like a real client, it
// records the versions that it receives.
type deltaTestClient struct {
	node   string
	typ    string
	sub    stream.Subscription
	ch     chan DeltaResponse
	nonce  string
	open   bool
	plain  bool // If true, the cache gets a Subscription that is not a DeltaSubscription.
	value  bool // If true, the cache gets a stream.Subscription value, like the server gives it.
	cancel func()
}

func newDeltaTestClient(node, typ string, subscribed []string, initial map[string]string) *deltaTestClient {
	return &deltaTestClient{
		node: node,
		typ:  typ,
		sub:  stream.NewDeltaSubscription(subscribed, nil, initial, true),
		ch:   make(chan DeltaResponse, 4),
	}
}

// subscription returns the value that the client gives to the cache.
func (c *deltaTestClient) subscription() Subscription {
	switch {
	case c.plain:
		return plainSubscription{&c.sub}
	case c.value:
		return c.sub
	default:
		return &c.sub
	}
}

// clear forgets the watch, because ClearSnapshot drops the watches of the node.
func (c *deltaTestClient) clear() {
	c.open = false
	c.cancel = nil
}

// watch opens a watch if none is open.
func (c *deltaTestClient) watch(t *testing.T, cache SnapshotCache) {
	t.Helper()
	if c.open {
		return
	}
	c.request(t, cache, false)
}

// request sends a request, like a stream does. A request replaces an open watch. If nack
// is true, the request has an error detail.
func (c *deltaTestClient) request(t *testing.T, cache SnapshotCache, nack bool) {
	t.Helper()
	if c.cancel != nil {
		c.cancel()
	}
	req := &DeltaRequest{Node: &core.Node{Id: c.node}, TypeUrl: c.typ, ResponseNonce: c.nonce}
	if nack {
		req.ErrorDetail = &rpcstatus.Status{Code: int32(codes.InvalidArgument), Message: "rejected"}
	}
	cancel, err := cache.CreateDeltaWatch(req, c.subscription(), c.ch)
	require.NoError(t, err)
	c.cancel = cancel
	c.open = true
}

// mustDeltaOutcome converts a response to an outcome. It panics if the response cannot be
// marshaled.
func mustDeltaOutcome(r DeltaResponse) deltaOutcome {
	out, err := r.GetDeltaDiscoveryResponse()
	if err != nil {
		panic(fmt.Sprintf("marshal delta response: %v", err))
	}
	o := deltaOutcome{
		system:   out.GetSystemVersionInfo(),
		updated:  map[string]string{},
		encoded:  map[string]string{},
		returned: r.GetReturnedResources(),
	}
	for _, res := range out.GetResources() {
		o.updated[res.GetName()] = res.GetVersion()
		o.encoded[res.GetName()] = hex.EncodeToString(res.GetResource().GetValue())
	}
	o.removed = append(o.removed, out.GetRemovedResources()...)
	// Order of removed names is not defined.
	slices.Sort(o.removed)
	return o
}

// drain returns the pending response, or nil if no response is pending.
func (c *deltaTestClient) drain(t *testing.T) *deltaOutcome {
	t.Helper()
	select {
	case r := <-c.ch:
		o := mustDeltaOutcome(r)
		// A client with a plain Subscription cannot use the apply path.
		if c.plain {
			c.sub.SetReturnedResources(r.GetReturnedResources())
		} else {
			applyDeltaResponse(&c.sub, r)
		}
		c.open = false
		c.nonce = "1"
		return &o
	default:
		return nil
	}
}

// newDiffClient returns a client for the real cache and for the reference model. Both start
// with the known versions in initial.
func newDiffClient(node, typ string, subscribed []string, initial map[string]string) *diffClient {
	return &diffClient{
		real:      newDeltaTestClient(node, typ, subscribed, maps.Clone(initial)),
		reference: &referenceDeltaClient{node: node, typ: typ, sub: stream.NewDeltaSubscription(subscribed, nil, maps.Clone(initial), true)},
	}
}

// compare checks the response of the cache, if any, and the known versions against the
// reference model. It returns the response, or nil if the cache sent none.
func (c *diffClient) compare(t *testing.T, msg string) *deltaOutcome {
	t.Helper()
	got := c.real.drain(t)
	want := c.reference.pending
	c.reference.pending = nil
	if want == nil {
		require.Nil(t, got, "unexpected response: %s", msg)
	} else {
		require.NotNil(t, got, "missing response: %s", msg)
		require.Equal(t, want.system, got.system, msg)
		require.Equal(t, want.updated, got.updated, msg)
		require.Equal(t, want.encoded, got.encoded, msg)
		require.Equal(t, want.removed, got.removed, msg)
		require.True(t, maps.Equal(want.returned, got.returned), "returned resources differ: %s\nwant %v\ngot  %v", msg, want.returned, got.returned)
	}
	require.True(t, maps.Equal(c.reference.sub.ReturnedResources(), c.real.sub.ReturnedResources()),
		"known versions differ: %s\nwant %v\ngot  %v", msg, c.reference.sub.ReturnedResources(), c.real.sub.ReturnedResources())
	require.Equal(t, c.reference.nonce, c.real.nonce, msg)
	return got
}

// TestSetSnapshotWithChangesMatchesRebuiltSnapshots compares two caches. The first cache gets
// chains of snapshots from WithChanges, some chains with snapshots that are not set, and some
// snapshots from NewSnapshot. The second cache gets the same content, always from NewSnapshot.
// Each delta response from the two caches must be identical.
func TestSetSnapshotWithChangesMatchesRebuiltSnapshots(t *testing.T) {
	const (
		node  = "n"
		names = 20
		steps = 60
		seeds = 12
	)
	for _, reuse := range []bool{false, true} {
		t.Run(map[bool]string{false: "default", true: "reuse"}[reuse], func(t *testing.T) {
			for seed := range int64(seeds) {
				var opts []SnapshotCacheOption
				if reuse {
					opts = append(opts, WithReuseUnchangedResources())
				}
				logger := log.NewTestLogger(t)
				derived := NewSnapshotCache(false, IDHash{}, logger, opts...)
				rebuilt := NewSnapshotCache(false, IDHash{}, logger, opts...)

				rng := rand.New(rand.NewSource(seed)) //nolint:gosec // Fixed seeds make the sequences reproducible.
				typeURLs := []string{resource.ClusterType, resource.EndpointType}
				state := map[string]map[string]types.Resource{resource.ClusterType: {}, resource.EndpointType: {}}
				versions := map[string]string{resource.ClusterType: "0", resource.EndpointType: "0"}
				for i := range names {
					for _, typ := range typeURLs {
						name := fmt.Sprintf("r%02d", i)
						state[typ][name] = diffResource(typ, name, 0)
					}
				}
				// scratch builds the current content with NewSnapshot.
				scratch := func() *Snapshot {
					in := map[resource.Type][]types.Resource{}
					for typ, rs := range state {
						for _, r := range rs {
							in[typ] = append(in[typ], r)
						}
					}
					return snapshotWithVersions(t, in, versions)
				}
				newClients := func() []*deltaTestClient {
					return []*deltaTestClient{
						newDeltaTestClient(node, resource.ClusterType, nil, nil),
						newDeltaTestClient(node, resource.ClusterType, []string{"r01", "r02", "r05", "zz"}, nil),
						newDeltaTestClient(node, resource.EndpointType, nil, nil),
					}
				}
				clientsA, clientsB := newClients(), newClients()
				compare := func(step int) {
					t.Helper()
					for i := range clientsA {
						require.Equal(t, clientsB[i].drain(t), clientsA[i].drain(t), "seed %d step %d client %d", seed, step, i)
					}
				}
				rewatch := func() {
					for i := range clientsA {
						clientsA[i].watch(t, derived)
						clientsB[i].watch(t, rebuilt)
					}
				}

				cur := scratch()
				require.NoError(t, derived.SetSnapshot(context.Background(), node, cur))
				require.NoError(t, rebuilt.SetSnapshot(context.Background(), node, scratch()))
				rewatch()
				compare(-1)

				for step := range steps {
					// Some clients do not receive every snapshot, so the cache must respond to older versions.
					if rng.Intn(3) > 0 {
						rewatch()
						compare(step)
					}

					typ := typeURLs[rng.Intn(2)]
					var update []types.Resource
					var del []string
					seen := map[string]bool{}
					for range rng.Intn(4) {
						name := fmt.Sprintf("r%02d", rng.Intn(names+10))
						if seen[name] {
							continue
						}
						seen[name] = true
						// The same generation gives byte-identical content.
						update = append(update, diffResource(typ, name, rng.Intn(3)))
					}
					for range rng.Intn(3) {
						if name := fmt.Sprintf("r%02d", rng.Intn(names+10)); !seen[name] {
							del = append(del, name)
						}
					}
					versions[typ] = strconv.Itoa(step + 1)
					for _, r := range update {
						state[typ][GetResourceName(r)] = r
					}
					for _, name := range del {
						delete(state[typ], name)
					}

					switch mode := rng.Intn(10); {
					case mode < 7:
						next, err := cur.WithChanges(typ, versions[typ], update, del)
						require.NoError(t, err)
						cur = next
					case mode < 8:
						// Set only the second derived snapshot. The first derived snapshot is not set.
						mid, err := cur.WithChanges(typ, "mid", update, del)
						require.NoError(t, err)
						next, err := mid.WithChanges(typ, versions[typ], nil, nil)
						require.NoError(t, err)
						cur = next
					default:
						cur = scratch()
					}
					require.NoError(t, derived.SetSnapshot(context.Background(), node, cur))
					require.NoError(t, rebuilt.SetSnapshot(context.Background(), node, scratch()))
					compare(step)

					// A version map that the cache built must equal a version map hashed from all resources.
					if cur.VersionMap != nil {
						require.True(t, reflect.DeepEqual(freshVersionMap(t, cur), cur.VersionMap), "seed %d step %d", seed, step)
					}
				}
			}
		})
	}
}

// diffSnapState is the content of a snapshot in the model of the differential test: the
// generation of each resource and the version of each type.
type diffSnapState struct {
	gens     map[string]map[string]int // Type to name to generation.
	versions map[string]string         // Type to version.
}

func (s diffSnapState) clone() diffSnapState {
	out := diffSnapState{gens: map[string]map[string]int{}, versions: maps.Clone(s.versions)}
	for typ, names := range s.gens {
		out.gens[typ] = maps.Clone(names)
	}
	return out
}

// diffResource returns a resource. The same generation gives byte-identical content, and
// each generation gives different content.
func diffResource(typ, name string, gen int) types.Resource {
	if typ == resource.ClusterType {
		return &cluster.Cluster{Name: name, AltStatName: strconv.Itoa(gen)}
	}
	return &endpoint.ClusterLoadAssignment{
		ClusterName: name,
		Policy:      &endpoint.ClusterLoadAssignment_Policy{OverprovisioningFactor: wrapperspb.UInt32(uint32(gen) + 1)},
	}
}

// snapshotWithVersions builds a snapshot with NewSnapshot and sets the version of each type.
func snapshotWithVersions(t *testing.T, in map[resource.Type][]types.Resource, versions map[string]string) *Snapshot {
	t.Helper()
	snap, err := NewSnapshot("x", in)
	require.NoError(t, err)
	for typ, version := range versions {
		idx := GetResponseType(typ)
		r := snap.Resources[idx]
		r.Version = version
		snap.Resources[idx] = r
	}
	return snap
}

// build returns a snapshot of the content, made with NewSnapshot.
func (s diffSnapState) build(t *testing.T) *Snapshot {
	t.Helper()
	in := map[resource.Type][]types.Resource{}
	for typ, names := range s.gens {
		for name, gen := range names {
			in[typ] = append(in[typ], diffResource(typ, name, gen))
		}
	}
	return snapshotWithVersions(t, in, s.versions)
}

// shortType returns the last part of a type URL, for messages.
func shortType(typ string) string {
	return typ[strings.LastIndex(typ, ".")+1:]
}

// diffNode is the state of one node in the differential test.
type diffNode struct {
	id string
	// head is the newest snapshot that the test built for the node. The cache can have an
	// older snapshot.
	head      *Snapshot
	headState diffSnapState
	// set is the snapshot that the cache has, or nil.
	set      *Snapshot
	setState diffSnapState
	// reference is the snapshot of the reference model, or nil.
	reference *Snapshot
}

// diffClient is one client in both worlds of the differential test.
type diffClient struct {
	real      *deltaTestClient
	reference *referenceDeltaClient
}

// differentialSeedsEnv names the environment variable that sets the number of seeds of
// TestDeltaDifferentialAgainstReference.
const differentialSeedsEnv = "DELTA_DIFFERENTIAL_SEEDS"

// differentialSeeds returns the number of seeds to run. The default keeps the package
// below the 30s timeout of make test under -race on CI runners.
func differentialSeeds(t *testing.T) int64 {
	t.Helper()
	if v := os.Getenv(differentialSeedsEnv); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		require.NoError(t, err, differentialSeedsEnv)
		return n
	}
	return 50
}

// TestDeltaDifferentialAgainstReference sends the same random operations to a SnapshotCache
// and to a model of the delta logic at commit 450678310. For each client, the sequence of
// responses and the known versions after each operation must be identical.
//
// Set DELTA_DIFFERENTIAL_SEEDS to run more seeds.
func TestDeltaDifferentialAgainstReference(t *testing.T) {
	t.Parallel()
	const ops = 300
	for seed := range differentialSeeds(t) {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			runDeltaDifferential(t, seed, ops)
		})
	}
}

// Names and versions that the snapshots of the test never have.
const (
	// absentName is a name that a client can subscribe to. No resource has it.
	absentName = "zz"
	// goneName is a name that a client knows from an earlier connection. The snapshot never has it.
	goneName = "gone"
	// staleVersion is a version that no resource has.
	staleVersion = "stale"
)

// deriveKind selects the changes that derive makes with WithChanges.
type deriveKind int

const (
	// deriveUpdatesAndDeletes updates some resources and deletes some resources.
	deriveUpdatesAndDeletes deriveKind = iota
	// deriveDeletesOnly deletes resources and updates none.
	deriveDeletesOnly
	// deriveUpdatesOnly updates resources and deletes none.
	deriveUpdatesOnly
	// deriveDuplicateDeletes updates some resources and names each deleted resource twice.
	deriveDuplicateDeletes
	// deriveVersionOnly changes the version of the type and nothing else.
	deriveVersionOnly
	numDeriveKinds
)

func runDeltaDifferential(t *testing.T, seed int64, ops int) {
	t.Helper()
	const names = 14
	typeURLs := []string{resource.ClusterType, resource.EndpointType}
	rng := rand.New(rand.NewSource(seed)) //nolint:gosec // Fixed seeds make the sequences reproducible.
	ctx := context.Background()
	// The ACK decisions have their own stream, so the operations do not depend on the
	// number of responses that the cache sends.
	ackRng := rand.New(rand.NewSource(seed + 1)) //nolint:gosec // Fixed seeds make the sequences reproducible.
	var opts []SnapshotCacheOption
	if rng.Intn(2) == 0 {
		opts = append(opts, WithReuseUnchangedResources())
	}
	cache := NewSnapshotCache(rng.Intn(2) == 0, IDHash{}, log.NewTestLogger(t), opts...)

	name := func(i int) string { return fmt.Sprintf("r%02d", i) }
	version := 0
	nextVersion := func() string {
		version++
		return strconv.Itoa(version)
	}

	nodes := make([]*diffNode, 3)
	for i := range nodes {
		st := diffSnapState{gens: map[string]map[string]int{}, versions: map[string]string{}}
		for _, typ := range typeURLs {
			st.gens[typ] = map[string]int{}
			st.versions[typ] = "0"
			for range 6 {
				st.gens[typ][name(rng.Intn(names))] = rng.Intn(3)
			}
		}
		nodes[i] = &diffNode{id: fmt.Sprintf("n%d", i), headState: st}
	}

	var clients []*diffClient
	var trace []string
	logf := func(format string, args ...any) { trace = append(trace, fmt.Sprintf(format, args...)) }

	// referenceSnapshot returns the snapshot of the node in the reference model, or nil.
	referenceSnapshot := func(n *diffNode) ResourceSnapshot {
		if n.reference == nil {
			return nil
		}
		require.NoError(t, n.reference.ConstructVersionMap())
		return n.reference
	}
	nodeOf := func(id string) *diffNode {
		for _, n := range nodes {
			if n.id == id {
				return n
			}
		}
		panic("unknown node " + id)
	}

	// subscriptionNames picks names for a subscription.
	subscriptionNames := func() []string {
		var out []string
		for range rng.Intn(4) {
			out = append(out, name(rng.Intn(names)))
		}
		return out
	}
	newClient := func() {
		n := nodes[rng.Intn(len(nodes))]
		typ := typeURLs[rng.Intn(len(typeURLs))]
		var subscribed []string
		switch rng.Intn(5) {
		case 0: // Legacy wildcard.
		case 1:
			subscribed = []string{"*"}
		case 2:
			subscribed = append([]string{name(rng.Intn(names))}, subscriptionNames()...)
		case 3: // Wildcard and an explicit name.
			subscribed = append([]string{"*", name(rng.Intn(names))}, subscriptionNames()...)
		default:
			subscribed = append([]string{name(rng.Intn(names)), absentName}, subscriptionNames()...)
		}
		// Some clients start with versions from an earlier connection.
		var initial map[string]string
		if rng.Intn(3) == 0 {
			initial = map[string]string{}
			if snap := referenceSnapshot(n); snap != nil {
				// Map order is random, so sort the names to keep the draws of rng in a fixed order.
				versionMap := snap.GetVersionMap(typ)
				for _, known := range slices.Sorted(maps.Keys(versionMap)) {
					if rng.Intn(2) == 0 {
						initial[known] = versionMap[known]
					}
				}
			}
			initial[name(rng.Intn(names))] = staleVersion
			initial[goneName] = staleVersion
		}
		c := newDiffClient(n.id, typ, subscribed, initial)
		c.real.plain = len(clients)%2 == 1
		// The server gives the cache a stream.Subscription value. Half of the clients
		// that are not plain do the same.
		c.real.value = !c.real.plain && rng.Intn(2) == 0
		clients = append(clients, c)
		logf("new client %d on %s %s subscribed %v initial %v plain %t value %t", len(clients)-1, n.id, shortType(typ), subscribed, initial, c.real.plain, c.real.value)
		c.real.request(t, cache, false)
		c.reference.request(referenceSnapshot(n))
	}

	request := func(c *diffClient, nack bool) {
		c.real.request(t, cache, nack)
		c.reference.request(referenceSnapshot(nodeOf(c.real.node)))
	}

	// settle compares the response and the known versions of each client until no client
	// gets a response. A client that gets a response sends its ACK at once 7 times in 10.
	// Otherwise it can send a late ACK when a later operation picks it.
	settle := func(op int) {
		t.Helper()
		for round := 0; ; round++ {
			require.Less(t, round, 10, "seed %d op %d: clients keep responding", seed, op)
			responded := false
			for i, c := range clients {
				msg := fmt.Sprintf("seed %d op %d client %d\ntrace: %v", seed, op, i, trace[max(0, len(trace)-8):])
				if got := c.compare(t, msg); got != nil {
					responded = true
					if ackRng.Intn(10) < 7 {
						request(c, false)
					}
				}
			}
			if !responded {
				return
			}
		}
	}

	// set gives the head snapshot of the node to the cache and to the reference model.
	set := func(n *diffNode) {
		require.NoError(t, cache.SetSnapshot(ctx, n.id, n.head))
		n.set, n.setState = n.head, n.headState.clone()
		n.reference = n.setState.build(t)
		for _, c := range clients {
			if c.reference.node == n.id {
				c.reference.onSnapshot(referenceSnapshot(n))
			}
		}
	}
	// ensureHead builds a head snapshot if the node has none.
	ensureHead := func(n *diffNode) {
		if n.head == nil {
			n.head = n.headState.build(t)
		}
	}
	// derive makes a new head with WithChanges and updates the model to match. The kind
	// selects the changes.
	derive := func(n *diffNode, kind deriveKind) {
		ensureHead(n)
		typ := typeURLs[rng.Intn(len(typeURLs))]
		var update []types.Resource
		var del []string
		seen := map[string]bool{}
		if kind == deriveUpdatesAndDeletes || kind == deriveUpdatesOnly || kind == deriveDuplicateDeletes {
			for range rng.Intn(4) {
				nm := name(rng.Intn(names))
				if seen[nm] {
					continue
				}
				seen[nm] = true
				gen := rng.Intn(3)
				update = append(update, diffResource(typ, nm, gen))
				n.headState.gens[typ][nm] = gen
			}
		}
		if kind == deriveUpdatesAndDeletes || kind == deriveDeletesOnly || kind == deriveDuplicateDeletes {
			for range 1 + rng.Intn(3) {
				nm := name(rng.Intn(names))
				if seen[nm] {
					continue
				}
				del = append(del, nm)
				if kind == deriveDuplicateDeletes {
					// A name twice in the deletes.
					del = append(del, nm)
				}
				delete(n.headState.gens[typ], nm)
			}
		}
		v := nextVersion()
		next, err := n.head.WithChanges(typ, v, update, del)
		require.NoError(t, err)
		n.head = next
		n.headState.versions[typ] = v
		logf("derive %s %s update %d delete %v kind %d", n.id, shortType(typ), len(update), del, kind)
	}

	for range 5 {
		newClient()
	}
	settle(-1)

	for op := range ops {
		n := nodes[rng.Intn(len(nodes))]
		switch pick := rng.Intn(100); {
		case pick < 20: // WithChanges, set.
			derive(n, deriveKind(rng.Intn(int(numDeriveKinds))))
			set(n)
			logf("set %s derived", n.id)
		case pick < 26: // NewSnapshot, set.
			n.head = nil
			for _, typ := range typeURLs {
				if rng.Intn(2) == 0 {
					n.headState.versions[typ] = nextVersion()
				}
			}
			ensureHead(n)
			set(n)
			logf("set %s new", n.id)
		case pick < 30: // The same pointer again.
			if n.set == nil {
				continue
			}
			n.head, n.headState = n.set, n.setState.clone()
			set(n)
			logf("set %s again", n.id)
		case pick < 34: // A snapshot of another node.
			other := nodes[rng.Intn(len(nodes))]
			if other == n || other.head == nil {
				continue
			}
			n.head, n.headState = other.head, other.headState.clone()
			set(n)
			logf("set %s from %s", n.id, other.id)
		case pick < 40: // A snapshot that the test builds and never sets.
			derive(n, deriveKind(rng.Intn(int(numDeriveKinds))))
			logf("skip %s", n.id)
		case pick < 42: // ClearSnapshot.
			cache.ClearSnapshot(n.id)
			n.head, n.set, n.reference = nil, nil, nil
			for _, c := range clients {
				if c.reference.node == n.id {
					c.reference.clear()
					c.real.clear()
				}
			}
			logf("clear %s", n.id)
		case pick < 58: // ACK.
			i := rng.Intn(len(clients))
			request(clients[i], false)
			logf("ack client %d", i)
		case pick < 63: // NACK.
			i := rng.Intn(len(clients))
			request(clients[i], true)
			logf("nack client %d", i)
		case pick < 76: // Subscribe or unsubscribe.
			i := rng.Intn(len(clients))
			c := clients[i]
			var subscribe, unsubscribe []string
			pool := append(subscriptionNames(), "*", absentName)
			chosen := pool[rng.Intn(len(pool))]
			if rng.Intn(2) == 0 {
				subscribe = []string{chosen}
			} else {
				unsubscribe = []string{chosen}
			}
			c.updateSubscriptions(subscribe, unsubscribe)
			request(c, false)
			logf("client %d subscribe %v unsubscribe %v", i, subscribe, unsubscribe)
		case pick < 80: // A new client.
			if len(clients) >= 16 {
				continue
			}
			newClient()
		case pick < 84: // A garbage collection, which clears weak references.
			runtime.GC()
			logf("gc")
		default:
			continue
		}
		settle(op)
	}
}
