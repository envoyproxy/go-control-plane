# SnapshotCache

[SnapshotCache](https://github.com/envoyproxy/go-control-plane/blob/main/pkg/cache/v3/simple.go#L40) is a snapshot-based caching mechanism that maintains a versioned config snapshot per node. See the original README scope section for more detailed explanations on the individual cache systems.

> *NOTE*: SnapshotCache can operate as a REST or bi-di streaming xDS server

## Create a Snapshot Cache

To create a snapshot cache, we simply call the provided constructor:
```go
// Create a cache
cache := cache.NewSnapshotCache(false, cache.IDHash{}, nil)
```
This `cache` object holds a fully compliant [SnapshotCache](https://github.com/envoyproxy/go-control-plane/blob/main/pkg/cache/v3/simple.go#L40) with the necessary methods to manage a configuration cache lifecycle.

> *NOTE*: The cache needs a high access level inside the management server as it's the source of truth for xDS resources.

## Snapshots

Snapshots are groupings of resources at a given point in time for a node cluster. In other words Envoy's and consuming xDS clients registering as node `abc` all share a snapshot of config. This snapshot is the singular source of truth in the cache that represents config for any of those consumers.

> *NOTE*: Snapshots can be partial, e.g., only including RDS or EDS resources. 

```go
snap, err := cache.NewSnapshot("v0", map[resource.Type][]types.Resource{
    resource.EndpointType:        endpoints,
    resource.ClusterType:         clusters,
    resource.RouteType:           routes,
    resource.ScopedRouteType:     scopedRoutes,
    resource.ListenerType:        listeners,
    resource.RuntimeType:         runtimes,
    resource.SecretType:          secrets,
    resource.ExtensionConfigType: extensions,
})
```

For a more in-depth example of how to genereate a snapshot, explore our example found [here](https://github.com/envoyproxy/go-control-plane/blob/main/internal/example/resource.go#L168).

We recommend verifying that your new `snapshot` is consistent within itself meaning that the dependent resources are exactly listed in the snapshot:

```go
if err := snapshot.Consistent(); err != nil {
   l.Errorf("snapshot inconsistency: %+v\n%+v", snapshot, err)
   os.Exit(1)
}
```

- all EDS resources are listed by name in CDS resources
- all SRDS/RDS resources are listed by name in LDS resources
- all RDS resources are listed by name in SRDS resources

> *NOTE*: Clusters and Listeners are requested without name references, so Envoy will accept the snapshot list of clusters as-is even if it does not match all references found in xDS.

Setting a snapshot is as simple as:
```go
// Add the snapshot to the cache
if err := cache.SetSnapshot("envoy-node-id", snapshot); err != nil {
    l.Errorf("snapshot error %q for %+v", err, snapshot)
    os.Exit(1)
}
```

This will trigger all open watches internal to the caching [config watchers](https://github.com/envoyproxy/go-control-plane/blob/main/pkg/cache/v3/cache.go#L45) and anything listening for changes will received updates and responses from the new snapshot.

*Note*: that a node ID must be provided along with the snapshot object. Internally a mapping of the two is kept so each node can receive the latest version of its configuration.

## Update part of a snapshot

To change some resources of one or more types, use `WithChanges`. This saves the cache work for delta xDS clients. `WithChanges` returns a new snapshot. It does not change the current snapshot.

`WithChanges` takes a map from resource type to a `ChangeSet`. Each `ChangeSet` holds the new version of the type, the resources to add or replace, and the names of the resources to remove. Use `ResourcesWithTTL` for resources that have a time-to-live (TTL).

```go
next, err := snap.WithChanges(map[resource.Type]cache.ChangeSet{
    resource.ClusterType:  {Version: "v2", Resources: []types.Resource{cluster}},
    resource.EndpointType: {Version: "v2", Resources: []types.Resource{assignment}},
    resource.RouteType:    {Version: "v2", Resources: []types.Resource{route}, Delete: []string{"old-route"}},
})
if err != nil {
    return err
}
if err := snapshotCache.SetSnapshot(ctx, "envoy-node-id", next); err != nil {
    return err
}
```

A type that is not in the map keeps its resources and its version.

`WithChanges` marshals and hashes the resources that you add or replace. It returns an error in these cases:

- `snap` is nil.
- The map is empty.
- A type is not a known resource type.
- The `Version` of a `ChangeSet` is empty.
- A resource is nil.
- A name occurs two times in `Resources`, or two times in `ResourcesWithTTL`.
- A name is in both `Resources` and `ResourcesWithTTL`.
- A name is in `Delete` and also in `Resources` or in `ResourcesWithTTL`.
- A resource does not marshal.

A name that occurs two times in `Delete` is valid. A name in `Delete` that `snap` does not hold has no effect.

For each unchanged resource, the cache reuses the version from `snap`. It does this only if all of these conditions are true:

- You set `next` on a node whose current snapshot is `snap`.
- The cache built the versions of `snap`. The cache builds them when it creates a delta watch for the node. It also builds them when you set `snap` while the node has an open delta watch.
- You do not replace an entry of `Resources` in `snap` or `next`.

If a condition is false, the cache builds the versions of all types as for a snapshot from `NewSnapshot`. It never builds the versions from `snap` for only some of the types.

Do not change a resource after you add it to a snapshot. Do not write to the `Items` maps of `snap` or `next`, because the two snapshots share these maps. The cache cannot detect these changes, so delta clients do not get them.

### Rules for callers

- **A changed EDS Cluster on a state-of-the-world stream.** This rule works only when all of these conditions are true:
  - `ads` is true in `NewSnapshotCache`.
  - The server uses `sotw.WithOrderedADS`.
  - The snapshot of the node holds only the ClusterLoadAssignments that the client requests. This is true when the client sends its request, and also when you set the new snapshot. The cache does not respond to a request whose names omit a resource of the type.

  If a `ChangeSet` adds or updates an EDS Cluster whose ClusterLoadAssignment the client holds, also give `resource.EndpointType` a new `Version`. Otherwise Envoy keeps the Cluster warming until `initial_fetch_timeout` ends. If the Cluster watch is not open when you set the snapshot, the cache sends the ClusterLoadAssignment response first. Envoy then keeps the Cluster warming until the timeout, as for a snapshot from `NewSnapshot`.
- **A changed EDS Cluster on a delta stream.** This API has no way to send the ClusterLoadAssignment again.
- **The same version with changes.** `WithChanges` accepts a `ChangeSet` whose `Version` equals the version of the type in `snap`. Delta streams then get the changes, and state-of-the-world streams get nothing. Use a new `Version`.
- **Deletions across types.** With `ads` set to true in `NewSnapshotCache`, the cache sends Clusters before Routes. The client can remove a deleted Cluster before it gets the Route that stops naming the Cluster. Derive one snapshot with the additions, and set it. Then derive the next snapshot with the deletions, and set it.
- **A new resource that a client has not requested yet.** If the client requests resources by name, the cache does not send the new resource when you set the snapshot. The client gets the resource after it requests the name. This is the same as for any snapshot.
