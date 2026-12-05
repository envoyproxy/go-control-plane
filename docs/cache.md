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

## Resource TTLs for delta xDS

Set a TTL on a resource to make a delta client remove the resource if the control plane
stops sending it. Create the cache with `NewSnapshotCacheWithHeartbeating`. The cache then sends
a heartbeat for each resource that has a TTL. A heartbeat has the version and the TTL of
the resource, and no body.

Use a heartbeat interval that is less than half of the shortest TTL. A longer interval can
let a TTL expire between two heartbeats. Each heartbeat costs work for each resource with a TTL
in each watch. With many streams and many such resources, use a longer interval.

Use this cache only with clients that support TTLs. A client that rejects every heartbeat
makes the cache send every resource with a TTL again at each interval.

The delta server knows the version of each resource with a TTL that the client holds,
because Envoy answers each response in order. A heartbeat carries that version. The cache
sends no heartbeat for a resource that has an update that Envoy has not answered.

If Envoy rejects an update, Envoy keeps the version that it had. Then:

- The cache sends heartbeats for the held version. Each heartbeat carries the TTL of the
  current resource.
- The cache does not send the rejected content again until the content changes.
- The cache sends no heartbeat for a resource that Envoy did not have before the update.
- The cache sends no heartbeat for a resource whose TTL the rejected update removes.

The second rule has one exception. In a rejected update with more than one resource, the
cache sends again each resource with a TTL that Envoy had no version of. The cache sends
these resources in smaller responses to find the resource that Envoy rejects. If Envoy
rejects a resource that the cache sends alone, the cache does not send that resource again.

Envoy rejects a heartbeat for a resource that Envoy no longer holds, for example after a
TTL expires. Then:

- The cache sends again, with their bodies, the resources whose current content Envoy
  accepted before.
- For the other resources, the cache sends heartbeats in smaller groups to find the
  resource that Envoy rejects. The cache then sends that resource again, alone and with
  its body.
- If Envoy rejects that resource, the cache stops the heartbeats for that resource only.
  Envoy then removes the resource when its TTL expires.

Do not set TTLs on `VirtualHost` resources. The cache sends no heartbeats for these
resources, so Envoy removes them when the TTL expires.

## Update part of a snapshot

To change some resources of one type, use `WithChanges`. This saves work for delta xDS clients. `WithChanges` returns a new snapshot. It does not change the current snapshot. Its arguments are the type, the new version of that type, the resources to add or update, and the names of the resources to remove.

```go
next, err := snap.WithChanges(resource.ClusterType, "v1", []types.Resource{updatedCluster}, []string{"old-cluster"})
if err != nil {
    return err
}
if err := cache.SetSnapshot(ctx, "envoy-node-id", next); err != nil {
    return err
}
```

`WithChanges` marshals and hashes the resources that you add or update, and returns an error if one fails.

For each unchanged resource, the cache reuses the version from `snap`. It does this only if all of these conditions are true:

- You set `next` on a node whose current snapshot is `snap`.
- The cache built the versions of `snap`. A delta watch on the node builds them.
- You do not replace an entry of `Resources` in `snap` or `next`.

If a condition is false, the cache hashes all resources, as for a snapshot from `NewSnapshot`.

Do not change a resource after you add it to a snapshot. Do not write to the `Items` maps of `snap` or `next`, because the two snapshots share these maps. The cache cannot detect these changes, so delta clients do not get them.

To change more than one type, call `WithChanges` one time for each type, on the result of the previous call. Set each snapshot of this chain on the node. If you set only the last snapshot, the cache hashes all resources.

For resources with a TTL, use `WithChangesWithTTLs`. The delta version of such a resource includes the TTL, so a change of only the TTL sends the resource again.

## Delta xDS with many clients

For each delta client that is up to date, the cost of an update depends on the number of changed resources, not on the total number of resources. To keep the cost low:

- Make each new snapshot with `WithChanges`.
- Set the same `*Snapshot` on all nodes that have the same configuration. The cache then finds the changed resources one time for all of these nodes. Do not set a copy of the snapshot, such as `*snap`.

Do not change a `Snapshot` after you pass it to `SetSnapshot`. To change the configuration, make a new snapshot.

The delta server of this module keeps clients up to date. If you write your own delta server, see [Custom delta servers](server.md#custom-delta-servers).
