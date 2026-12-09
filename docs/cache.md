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

To change some resources of one or more types, use `WithChanges`. It returns a new snapshot and does not change `snap`. When you set the new snapshot on a node whose current snapshot is `snap`, the cache reuses the hashes of the unchanged resources. This lowers the cost of delta xDS.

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

Each `ChangeSet` holds the new `Version` of its type, the `Resources` to add or replace, and the names to `Delete`. Put resources that have a time-to-live (TTL) in `ResourcesWithTTL`. A type that is not in the map keeps its resources and its version.

For invalid input, `WithChanges` returns an error. The `WithChanges` doc comment lists each case.

Follow these rules:

- Give each changed type a new `Version`. Without one, a state-of-the-world client does not get the change when you set the snapshot.
- If you add or update an EDS Cluster, also give `resource.EndpointType` a new `Version`. Otherwise Envoy can keep the Cluster warming until `initial_fetch_timeout` ends. A `ChangeSet` that holds only a `Version` is enough. This rule helps only a state-of-the-world client, and only with `ads` set to true in `NewSnapshotCache` and with `sotw.WithOrderedADS`. For a delta client, the cache cannot send an unchanged ClusterLoadAssignment again.
- Do not change a resource after you add it to a snapshot. Do not write to the `Items` maps of `snap` or `next`, because the two snapshots share these maps. The cache cannot detect these changes, so delta clients do not get them.
- With `ads` set to true, the cache sends Clusters before Listeners and Routes. To delete a Cluster that a Listener or a Route names, first set a snapshot that removes the name. Then set a snapshot that deletes the Cluster. Delete a ClusterLoadAssignment in the same snapshot as its Cluster.
