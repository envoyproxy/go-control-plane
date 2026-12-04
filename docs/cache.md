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

Set a TTL on a resource to make a delta client remove it if the control plane stops
sending it. Create the cache with `NewSnapshotCacheWithHeartbeating`. The cache then sends
a heartbeat for each resource that has a TTL. A heartbeat has the version and the TTL of
the resource, and no body.

Use a heartbeat interval that is less than half of the shortest TTL. A longer interval can
let a TTL expire between heartbeats. Each heartbeat costs work for each resource with a TTL
in each watch. With many streams and many such resources, use a longer interval.

Use this cache only with clients that support TTLs. A client that rejects every heartbeat
makes the cache send every resource with a TTL again at each interval.

The delta server knows the version of each TTL resource that the client holds, because
Envoy answers each response in order. A heartbeat carries that version. The cache sends no
heartbeat for a resource while Envoy has not answered an update of it.

If Envoy rejects an update, it keeps the version that it had. The cache sends heartbeats
for that version. A heartbeat at the held version carries the TTL of the current resource.
The cache does not send the rejected content again until the content changes. The
exception is a resource with a TTL that Envoy had no version of, in a rejected update with
more than one resource. The cache sends these resources again in smaller responses to find
the resource that Envoy rejects. It stops a resource that Envoy rejects alone. The cache
sends no heartbeat for a resource that Envoy did not have before the update. If Envoy
rejects an update that removes the TTL of a resource, the cache sends no heartbeat for
that resource.

Envoy rejects a heartbeat for a resource that it no longer holds, for example after a TTL
expired. The cache then sends again the resources whose current content Envoy accepted
before, with their bodies. For the other resources, the cache sends heartbeats in smaller
groups to find the resource that Envoy rejects. It sends that resource again with its
body, alone. If Envoy rejects it, the cache stops the heartbeats for that resource only.
Envoy then removes that resource when its TTL expires.

Do not set TTLs on VirtualHost resources. The cache sends no heartbeats for them, so Envoy
removes them when the TTL expires.
