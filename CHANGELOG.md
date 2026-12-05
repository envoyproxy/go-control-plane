# Changelog

## [Unreleased]

### Added

- `NewSnapshotCacheWithHeartbeating` sends heartbeats to delta watches, except for VirtualHost resources
- `RawDeltaResponse.Heartbeat` makes a delta response omit the resource bodies
- After a delta client rejects an update, heartbeats refresh the version that the client still holds. After a delta client rejects a heartbeat, the cache sends again the resources whose content the client accepted before, and sends heartbeats in smaller groups to find the resource that the client rejects
- `cache.HeldVersionsSubscription` is an optional interface of a subscription that knows the versions that a client holds after it rejected an update
- `stream.Subscription` has the methods `RecordHeldVersions`, `ClearHeldVersions`, `HeldVersions` and `ResetReturnedVersions`
- A type that wraps a subscription must also implement `HeldVersions`. Otherwise, heartbeats do not see the versions that a client holds after a NACK
- `Snapshot.WithChanges` and `Snapshot.WithChangesWithTTLs` derive a snapshot that differs from its parent in one resource type. When you set the derived snapshot on a node whose current snapshot is its parent, the cache marshals and hashes only the changed resources for delta xDS
- `cache.DeltaSubscription`, `(*stream.Subscription).ApplyReturnedResources` and `(*cache.RawDeltaResponse).ReturnedResourcesChanges` let a server update the returned resources of a delta subscription in place. The cost depends on the number of changed resources, not on the number of resources that the client has

### Changed

- `LinearCache` compares only the modified resources, instead of scanning the whole cache, for wildcard watches that are in sync with the cache
- Delta responses include the TTL of each resource that has one. Before, the snapshot cache did not send TTLs to delta clients. Envoy removes a resource when its TTL expires and the resource gets no update or heartbeat. If you set TTLs for delta clients, use `NewSnapshotCacheWithHeartbeating` with an interval that is less than half of the shortest TTL. If a delta client rejects a heartbeat, for example after a TTL expires, the cache sends again the resources whose content the client accepted before
- The delta version of a `Snapshot` resource with a TTL includes the TTL, so a change of only the TTL sends an update. After the upgrade, delta clients receive each resource with a TTL one more time. Treat versions as opaque
- For a custom `ResourceSnapshot`, delta responses send the versions from its `GetVersionMap` instead of a content hash. After the upgrade, delta clients receive each resource one more time
- After a delta client rejects an update with more than one resource, the delta server sends again, in smaller responses, the resources with a TTL that the client has no version of. Before, the server sent no rejected resource again until its content changed
- Heartbeats go to delta clients without a check of the `xds.config.supports-resource-ttl` client feature
- `NewTestRawDeltaResponse` includes the TTL in the version of a resource that has a TTL
- `OnStreamDeltaResponse` and custom servers that read `DeltaResponse` can receive heartbeat responses, in which the resources have no body
- Delta watches in `SnapshotCache` check only the changed resources for clients that are up to date
- Do not change a `Snapshot` after you pass it to `SetSnapshot` or after the cache builds its `VersionMap`. To change the configuration, make a new snapshot
- After `ApplyReturnedResources`, the map from `GetReturnedResources` of earlier responses is not valid
- A type that embeds `stream.Subscription` now has the promoted method `ReturnedSnapshot`. If the type changes the returned resources without the `Subscription` methods, it must override `ReturnedSnapshot` or call `SetReturnedResources`
- `RawDeltaResponse` now holds a `sync.Once`. Do not copy a `RawDeltaResponse` by value. Use a pointer
- Two `Snapshot` values with the same resources are no longer equal with `reflect.DeepEqual` after the cache or `ConstructVersionMap` uses them, because each holds its own delta state

### Fixed

- Ordered ADS sends `ExtensionConfig` resources after `Listener` resources and before `Route` resources
- The snapshot cache ignores an empty route name for a scoped route that has an inline route configuration
- The delta server now applies a queued response first, and then applies a subscription change that arrives after it. A custom `ConfigWatcher` can deliver a response after the server cancels its watch. That response no longer brings back names that the client unsubscribed from, unless the response sends them
- `LinearCache.NumCacheWatches` no longer goes below zero when the server cancels a watch that already got a response

## [0.15.0] - 2026-12-02

### Added

- `WithReuseUnchangedResources` snapshot cache option. A resource that is the same object, under the same name, as in the node's previous snapshot keeps its delta version. The cache does not marshal and hash it again, and delta responses use the bytes marshaled for hashing
- FilterChain resource type for the Filter Chain Discovery Service (FCDS)
- Locality Endpoint Discovery Service (LEDS) resource type
- Prefix and glob watches in `LinearCache`, for LEDS

### Changed

- `OnStreamClosed`, `OnStreamRequest`, `OnDeltaStreamClosed`, `OnStreamDeltaRequest` and `OnStreamDeltaResponse` take a `context`
- For types other than `Listener` and `Cluster`, state-of-the-world (sotw) responses from the snapshot cache contain only the changed resources, as the xDS protocol specifies
- `LinearCache.SetResources` returns an `error`
- The module requires Go 1.26

### Fixed

- The sotw ADS server drops responses for a type after the client unsubscribes from it

## [0.14.0] - 2025-11-04

### Added

- Server options to turn off legacy wildcard subscriptions
- `MuxCache.Fetch`

### Changed

- Caches receive a `Subscription` for each type, instead of the stream state
- `LinearCache` marshals and hashes each resource at most one time
- `LinearCache` shares more logic between delta and sotw watches
- The module requires Go 1.23

### Fixed

- The snapshot cache no longer loops on a request for a resource that is not in the cache, when the request is not wildcard
- `LinearCache` sotw watches include new resources after subscription changes
- `LinearCache` sotw watches return the full state when the type requires it
- `LinearCache` removes sotw watches that subscribe to several resources

## [0.13.4] - 2025-01-06

### Fixed

- The `envoy` module imports the previous root package, to prevent dependency upgrade issues

## [0.13.3] - 2025-01-02

### Changed

- The `go.mod` files do not specify a Go minor version

## [0.13.2] - 2024-12-23

### Changed

- The repository releases several Go modules. This module versions the core components, such as the cache and the server. The Envoy APIs move to the `envoy` and `contrib` modules
- The module requires Go 1.22.8

### Fixed

- The sotw server no longer panics when a cache does not know the resource type

## [0.13.1] - 2024-10-15

### Changed

- Updated the Envoy APIs

## [0.13.0] - 2024-08-09

### Added

- `detailed_metric` field in the rate limit descriptor

### Changed

- The module requires Go 1.21

### Fixed

- The consistency check includes the `DefaultFilterChain` of a listener
- `LinearCache` responds immediately to the first wildcard delta request
- Goroutine leak in `DeltaStreamHandler`

## [0.12.0] - 2024-01-02

### Added

- Ordered ADS mode for sotw
- Ordered responses for ADS delta watches

### Changed

- The module uses the v2 protobuf module internally
- Renamed `OnStreamDelatResponse` to `OnStreamDeltaResponse`
- `GetResourceName` has no special cases
- The cache warning log includes the request `TypeUrl` and `ResourceNames`

### Fixed

- Order of resources in ordered ADS responses

## [0.11.1] - 2023-05-28

### Changed

- Snapshots preallocate maps and slices for their resources
- Reverted the SDS update fix from 0.11.0, because an earlier change makes it unnecessary
- Updated `golang.org/x/net` to 0.7.0

### Fixed

- Loop variable scope issue

## [0.11.0] - 2023-01-30

### Added

- Added Node object to stream closed callbacks
- Added support for the RateLimit xDS Service
- Added support for thrift route config type on server resources
- Programmatic ADS client that supports communication with an xDS management server
- Added cache support for custom resource names with delta xDS

### Changed

- Envoy Protos Commit SHA: `a8a39af371cceaca4c08ce8637d5980fe14de151`
- Updated prometheus/client_model library to v0.3.0
- Bump sigs.k8s.io/aws-iam-authenticator from 0.5.9 to 0.6.1 in /examples/dyplomat
- Bump google.golang.org/grpc from 1.51.0 to 1.52.0

### Fixed

- Delta xDS properly closes watches when a stream is closed to release memory
- Fixed panic when sending certain resource heartbeats
- Fixed debug logs printing sensitive resource information
- Fixed watch state incorrectly tracking state updates over SDS

## [0.10.3] - 2022-06-28

### Added

- Initial support of the Virtual Host Discovery Service VHDS
- Added linear cache method `UpdateResources`

### Changed

- Documentation rewrite in the `/docs` folder
- Updated go module version to 1.16
- Exposed `ApiTypePrefix`
- Envoy Protos Commit SHA: `97dfffde06115e58261dbab3707ad70d5c86ba1f`

### Fixed

- Scoped routes consistency check
- Scoped routes references
- Fixed go routine leaks in server unit tests
- Linear cache no longer requires linear time for applying delta updates

## [0.10.2] - 2022-06-28

This release has the same code as 0.10.3.

## [0.10.1] - 2021-11-15

### Changed

- Envoy Protos Commit SHA: `9cc74781d818aaa58b9cca9602fe8dc62181…`
### Fixed

- Release to fix broken `GOSUMDB` checksum when using `v0.10.0`. Please pin to this release and ignore `v0.10.0`.


## [0.10.0] - 2021-11-01

### Added

- Added snapshot support in the Linear cache
- Added CI linting support
- Incremental xDS support for Linear and Mux caches
- Added Extension Configs support
- Added a default cache logger
- Added Scoped Routes Discovery Service - SRDS

### Changed

- Removed linearization in server API to preserve cache ordering
- SetSnapshot now takes a `context`
- Delta xDS now responds immediately for the first wildcard request in a delta stream if the corresponding snapshot exists and the response is empty
- Reworked snapshot API to faciliate additional xDS resources without changes
- Delta xDS won't delete non-existent resources in wildcard mode
- Simple cache now holds a read lock when cancelling a snapshot watch

### Fixed

- Delta xDS not registering another watch after resource sent
- Fixed data race in Linear cache
- State of the World now tracks known resource names per caller stream


## [0.9.9] - 2021-05-21

### Added

- Add snapshot support for ECDS
- Add cache support for xDS TTLs
- Add cache interfaces for incremental xDS
- Incremental simple cache implementation

### Changed

- Envoy APIs are at b6039234e526eeccdf332a7eb041729aaa1bc286
- Update dependencies to use `cncf/xds` instead of `cncf/udpa`
- Log ignoring a watch at warn level
- Removed support for V2 Envoy APIs in the server

### Fixed

- Go 1.16 compatibility fixes
- Fix a potential goroutine leak in stream handler

## [0.9.8] - 2020-12-07

### Changed

- Envoy APIs are at 1d44c27ff7d4ebdfbfd9a6acbcecf9631b107e30
- server: exit receiver go routine when context is done
- cache: align struct fields

## [0.9.7] - 2020-10-01

### Added

- secrets to the cache snapshots
- linearly versioned cache for a single type resources
- version prefix to the linear cache
- support for arbitrary type URLs in xDS server

### Changed

- Envoy APIs are at 241358e0ac7716fac24ae6c19c7dcea67357e70e
- split `server` package into `sotw` and `rest`

## [0.9.6] - 2020-07-04

### Added

- introduce Passthrough resource type for a pre-serialized xDS response

### Changed

- Envoy APIs are at 73fc620a34135a16070083f3c94b93d074f6e59f
- update dependencies: protobuf to v1.4.2 and grpc to v1.27.0 to support protobuf v2 development
- protobufs are generated with protobuf v2 toolchain
- updates to the wellknown extension names to use non-deprecated versions
- use LoggersFuncs struct to reduce boilerplate in debug logging
- use CallbackFuncs struct to reduce boilerplate in server callbacks

## [0.9.5] - 2020-04-01

### Added

- Added integration tests for v2 and v3 versions
- Cache implementation is replicated into xDS v2 and xDS v3 versions. You need to add to "v2" or "v3" suffix to imports to indicate which version to use (thanks @jyotimahapatra)

### Changed

- Updated Envoy SHA to 34fcdef99633947543070d5eadf32867e940694e
- Module requirement downgraded to go1.11
- `ExtAuthz` well known filter names are updated to the new Envoy format

### Removed

- v3 cache implementation removed GetStatusInfo and GetStatusKeys functions from the interface

### Known issues

- `set_node_on_first_message_only` may not work as expected due to an Envoy issue

[Unreleased]: https://github.com/envoyproxy/go-control-plane/compare/v0.15.0...HEAD
[0.15.0]: https://github.com/envoyproxy/go-control-plane/compare/v0.14.0...v0.15.0
[0.14.0]: https://github.com/envoyproxy/go-control-plane/compare/v0.13.4...v0.14.0
[0.13.4]: https://github.com/envoyproxy/go-control-plane/compare/v0.13.3...v0.13.4
[0.13.3]: https://github.com/envoyproxy/go-control-plane/compare/v0.13.2...v0.13.3
[0.13.2]: https://github.com/envoyproxy/go-control-plane/compare/v0.13.1...v0.13.2
[0.13.1]: https://github.com/envoyproxy/go-control-plane/compare/v0.13.0...v0.13.1
[0.13.0]: https://github.com/envoyproxy/go-control-plane/compare/v0.12.0...v0.13.0
[0.12.0]: https://github.com/envoyproxy/go-control-plane/compare/v0.11.1...v0.12.0
[0.11.1]: https://github.com/envoyproxy/go-control-plane/compare/v0.11.0...v0.11.1
[0.11.0]: https://github.com/envoyproxy/go-control-plane/compare/v0.10.3...v0.11.0
[0.10.3]: https://github.com/envoyproxy/go-control-plane/compare/v0.10.2...v0.10.3
[0.10.2]: https://github.com/envoyproxy/go-control-plane/compare/v0.10.1...v0.10.2
[0.10.1]: https://github.com/envoyproxy/go-control-plane/compare/v0.10.0...v0.10.1
[0.10.0]: https://github.com/envoyproxy/go-control-plane/compare/v0.9.9...v0.10.0
[0.9.9]: https://github.com/envoyproxy/go-control-plane/compare/v0.9.8...v0.9.9
[0.9.8]: https://github.com/envoyproxy/go-control-plane/compare/v0.9.7...v0.9.8
[0.9.7]: https://github.com/envoyproxy/go-control-plane/compare/v0.9.6...v0.9.7
[0.9.6]: https://github.com/envoyproxy/go-control-plane/compare/v0.9.5...v0.9.6
[0.9.5]: https://github.com/envoyproxy/go-control-plane/compare/v0.9.4...v0.9.5
