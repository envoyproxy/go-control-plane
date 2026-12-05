// Copyright 2018 Envoyproxy Authors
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

// Package cache defines a configuration cache for the server.
package cache

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"sync/atomic"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/envoyproxy/go-control-plane/pkg/cache/types"

	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
)

// Request is an alias for the discovery request type.
type Request = discovery.DiscoveryRequest

// DeltaRequest is an alias for the delta discovery request type.
type DeltaRequest = discovery.DeltaDiscoveryRequest

// Subscription stores the server view of the client state for a given resource type.
// This allows proper implementation of stateful aspects of the protocol (e.g. returning only some updated resources).
// Though the methods may return mutable parts of the state for performance reasons,
// the cache is expected to consider this state as immutable and thread safe between a watch creation and its cancellation.
type Subscription interface {
	// ReturnedResources returns the list of resources the client currently knows and their associated versions.
	// The versions are:
	//  - delta protocol: version of the specific resource set in the response.
	//  - sotw protocol: version of the global response when the resource was last sent.
	// The returned map must not be altered by the Cache.
	ReturnedResources() map[string]string

	// SubscribedResources returns the list of resources currently subscribed to by the client for the type.
	// For delta it keeps track of subscription updates across requests
	// For sotw it is a normalized view of the last request resources
	// The returned map must not be altered by the Cache.
	SubscribedResources() map[string]struct{}

	// SubscribedPrefixes returns the set of prefix glob subscriptions, keyed by the
	// prefix with the trailing glob removed but the separator kept (e.g. "collection/").
	// Exact-name subscriptions are NOT included here; see SubscribedResources.
	// The returned map must not be altered by the Cache.
	SubscribedPrefixes() map[string]struct{}

	// IsWildcard returns whether the client has a wildcard watch.
	// This considers subtleties related to the current migration of wildcard definitions within the protocol.
	// More details on the behavior of wildcard are present at https://www.envoyproxy.io/docs/envoy/latest/api-docs/xds_protocol#how-the-client-specifies-what-resources-to-return
	IsWildcard() bool
}

// HeldVersionsSubscription is a Subscription that knows the version of a resource that the
// client holds, if it differs from the returned version.
//
// The map can be nil. An entry replaces the returned version of the name in a heartbeat.
// The value is the version that the client holds. The value "" means that the client
// holds no version that a heartbeat can refresh now, so the cache sends no heartbeat for
// the name. The cache uses the map only for heartbeats. A type that wraps a subscription
// must also implement HeldVersions. Otherwise, the cache does not see the held versions.
type HeldVersionsSubscription interface {
	Subscription
	// HeldVersions returns, for each name, the version that the client holds. The cache
	// must not change the map.
	HeldVersions() map[string]string
}

// heldVersionsOf returns the held versions of sub, or nil if sub does not implement
// HeldVersionsSubscription.
func heldVersionsOf(sub Subscription) map[string]string {
	if h, ok := sub.(HeldVersionsSubscription); ok {
		return h.HeldVersions()
	}
	return nil
}

// DeltaSubscription is a Subscription that records which snapshot its returned
// resources match. With this information, the cache can compare only the
// resources that changed, not every resource. A Subscription that does not
// implement DeltaSubscription gets the same responses, but the cache compares
// every resource.
//
// The cache never changes a DeltaSubscription.
type DeltaSubscription interface {
	Subscription

	// ReturnedSnapshot returns an opaque value that identifies the snapshot
	// that ReturnedResources matches, or nil if it is unknown. Values are
	// compared with ==. Any change to the returned resources or to the
	// subscription (names, prefixes or wildcard), other than through a
	// response, must set it to nil. If it does not, the cache can skip updates
	// for the client. The value must be comparable. The cache treats a value
	// that is not of its own type as nil. Use a subscription with one cache
	// only, as with a snapshot.
	ReturnedSnapshot() any
}

// ConfigWatcher requests watches for configuration resources by a node, last
// applied version identifier, and resource names hint. The watch should send
// the responses when they are ready. The watch can be canceled by the
// consumer, in effect terminating the watch for the request.
// ConfigWatcher implementation must be thread-safe.
type ConfigWatcher interface {
	// CreateWatch returns a new open watch from a non-empty request.
	// This is the entrypoint to propagate configuration changes the
	// provided Response channel. State from the gRPC server is utilized
	// to make sure consuming cache implementations can see what the server has sent to clients.
	//
	// An individual consumer normally issues a single open watch by each type URL.
	//
	// The provided channel produces requested resources as responses, once they are available.
	//
	// Cancel is an optional function to release resources in the producer. If
	// provided, the consumer may call this function multiple times.
	CreateWatch(*Request, Subscription, chan Response) (cancel func(), err error)

	// CreateDeltaWatch returns a new open incremental xDS watch.
	// This is the entrypoint to propagate configuration changes the
	// provided DeltaResponse channel. State from the gRPC server is utilized
	// to make sure consuming cache implementations can see what the server has sent to clients.
	//
	// The provided channel produces requested resources as responses, or spontaneous updates in accordance
	// with the incremental xDS specification.
	//
	// Cancel is an optional function to release resources in the producer. If
	// provided, the consumer may call this function multiple times.
	CreateDeltaWatch(*DeltaRequest, Subscription, chan DeltaResponse) (cancel func(), err error)
}

// ConfigFetcher fetches configuration resources from cache.
type ConfigFetcher interface {
	// Fetch implements the polling method of the config cache using a non-empty request.
	Fetch(context.Context, *Request) (Response, error)
}

// Cache is a generic config cache with a watcher.
type Cache interface {
	ConfigWatcher
	ConfigFetcher
}

// Response is a wrapper around Envoy's DiscoveryResponse.
type Response interface {
	// GetDiscoveryResponse returns the Constructed DiscoveryResponse.
	GetDiscoveryResponse() (*discovery.DiscoveryResponse, error)

	// GetRequest returns the request that created the watch that we're now responding to.
	// This is provided to allow the caller to correlate the response with a request.
	// Generally this will be the latest request seen on the stream for the specific type.
	GetRequest() *discovery.DiscoveryRequest

	// GetVersion returns the version in the Response.
	// The version can be a property of the resources, allowing for optimizations in subsequent calls,
	// or simply an internal property of the cache which can be used for debugging.
	// The cache implementation should be able to determine if it can provide such optimization.
	//
	// Deprecated: use GetResponseVersion instead
	GetVersion() (string, error)

	// GetResponseVersion returns the version in the Response.
	// The version can be a property of the resources, allowing for optimizations in subsequent calls,
	// or simply an internal property of the cache which can be used for debugging.
	// The cache implementation should be able to determine if it can provide such optimization.
	GetResponseVersion() string

	// GetReturnedResources returns the map of resources and their versions returned in the subscription.
	// It may include more resources than directly set in the response to consider the full state of the client.
	// The caller is expected to provide this unchanged to the next call to CreateWatch as part of the subscription.
	GetReturnedResources() map[string]string

	// GetContext returns the context provided during response creation.
	GetContext() context.Context
}

// DeltaResponse is a wrapper around Envoy's DeltaDiscoveryResponse.
type DeltaResponse interface {
	// GetDeltaDiscoveryResponse returns the constructed DeltaDiscoveryResponse.
	GetDeltaDiscoveryResponse() (*discovery.DeltaDiscoveryResponse, error)

	// GetDeltaRequest returns the request that created the watch that we're now responding to.
	// This is provided to allow the caller to correlate the response with a request.
	// Generally this will be the latest request seen on the stream for the specific type.
	GetDeltaRequest() *discovery.DeltaDiscoveryRequest

	// GetSystemVersion returns the version in the DeltaResponse.
	// The version in delta response is not indicative of the resources included,
	// but an internal property of the cache which can be used for debugging.
	//
	// Deprecated: use GetResponseVersion instead
	GetSystemVersion() (string, error)

	// GetResponseVersion returns the version in the DeltaResponse.
	// The version in delta response is not indicative of the resources included,
	// but an internal property of the cache which can be used for debugging.
	GetResponseVersion() string

	// GetNextVersionMap provides the version map of the internal cache.
	// The version map consists of updated version mappings after this response is applied.
	//
	// For a RawDeltaResponse, see its GetReturnedResources for when the result is valid.
	//
	// Deprecated: use GetReturnedResources instead
	GetNextVersionMap() map[string]string

	// GetReturnedResources provides the version map of the internal cache.
	// The version map consists of updated version mappings after this response is applied.
	// For a RawDeltaResponse, see its GetReturnedResources for when the result is valid.
	GetReturnedResources() map[string]string

	// GetContext returns the context provided during response creation.
	GetContext() context.Context
}

// RawResponse is a pre-serialized xDS response containing the raw resources to
// be included in the final Discovery Response.
type RawResponse struct {
	// Request is the original request.
	Request *discovery.DiscoveryRequest

	// Version of the resources as tracked by the cache for the given type.
	// Proxy responds with this version as an acknowledgement.
	Version string

	// resources to be included in the response.
	resources []*cachedResource

	// returnedResources tracks the resources returned for the subscription and the version when it was last returned,
	// including previously returned ones when using non-full state resources.
	// It allows the cache to know what the client knows. The server will transparently forward this
	// across requests, and the cache is responsible for its interpretation.
	returnedResources map[string]string

	// Whether this is a heartbeat response. For xDS versions that support TTL, this
	// will be converted into a response that doesn't contain the actual resource protobuf.
	// This allows for more lightweight updates that server only to update the TTL timer.
	Heartbeat bool

	// Context provided at the time of response creation. This allows associating additional
	// information with a generated response.
	Ctx context.Context

	// marshaledResponse holds an atomic reference to the serialized discovery response.
	marshaledResponse atomic.Pointer[discovery.DiscoveryResponse]
}

// RawDeltaResponse is a pre-serialized xDS response that utilizes the delta discovery request/response objects.
type RawDeltaResponse struct {
	// Request is the latest delta request on the stream.
	DeltaRequest *discovery.DeltaDiscoveryRequest

	// SystemVersionInfo holds the currently applied response system version and should be used for debugging purposes only.
	SystemVersionInfo string

	// resources to be included in the response.
	resources []*cachedResource

	// removedResources is a list of resource aliases which should be dropped by the consuming client.
	removedResources []string

	// returnedResources tracks the resources returned for the subscription and the version when it was last returned,
	// including previously returned ones when using non-full state resources.
	// It allows the cache to know what the client knows. The server will transparently forward this
	// across requests, and the cache is responsible for its interpretation.
	returnedResources map[string]string

	// Heartbeat is true for a heartbeat response. A heartbeat response has no resource
	// bodies. Each resource has only its name, its version and its TTL. The client uses
	// a heartbeat to reset the TTL timer of each resource. A client such as Envoy treats
	// a resource as a heartbeat only if its version equals the version that the client
	// has. Otherwise, the client rejects the response. The delta server does not change
	// the returned resources of the subscription for a heartbeat response that answers
	// the current watch.
	Heartbeat bool

	// hasChangeSet is true if updated, removedResources and returnedSnapshot describe the
	// changes that this response makes to the returned resources of the client.
	hasChangeSet bool

	// updated holds the version of each resource that this response sends, by name.
	updated map[string]string

	// returnedSnapshot identifies the snapshot that the returned resources match after
	// this response. It is nil if it is unknown.
	returnedSnapshot any

	// baseReturned is the map of the subscription, not a copy. GetReturnedResources
	// builds the result from it on the first call, and then clears it.
	baseReturned map[string]string

	// buildReturned makes the first call of GetReturnedResources build returnedResources
	// from baseReturned one time.
	buildReturned sync.Once

	// Context provided at the time of response creation. This allows associating additional
	// information with a generated response.
	Ctx context.Context

	// Marshaled Resources to be included in the response.
	marshaledResponse atomic.Pointer[discovery.DeltaDiscoveryResponse]
}

var (
	_ Response      = &RawResponse{}
	_ DeltaResponse = &RawDeltaResponse{}
)

// PassthroughResponse is a pre constructed xDS response that need not go through marshaling transformations.
type PassthroughResponse struct {
	// Request is the original request.
	Request *discovery.DiscoveryRequest

	// The discovery response that needs to be sent as is, without any marshaling transformations.
	DiscoveryResponse *discovery.DiscoveryResponse

	ctx context.Context

	// ReturnedResources tracks the resources returned for the subscription and the version when it was last returned,
	// including previously returned ones when using non-full state resources.
	// It allows the cache to know what the client knows. The server will transparently forward this
	// across requests, and the cache is responsible for its interpretation.
	ReturnedResources map[string]string
}

// DeltaPassthroughResponse is a pre constructed xDS response that need not go through marshaling transformations.
type DeltaPassthroughResponse struct {
	// Request is the latest delta request on the stream
	DeltaRequest *discovery.DeltaDiscoveryRequest

	// NextVersionMap consists of updated version mappings after this response is applied
	NextVersionMap map[string]string

	// This discovery response that needs to be sent as is, without any marshaling transformations
	DeltaDiscoveryResponse *discovery.DeltaDiscoveryResponse

	ctx context.Context
}

var (
	_ Response      = &PassthroughResponse{}
	_ DeltaResponse = &DeltaPassthroughResponse{}
)

func NewTestRawResponse(req *discovery.DiscoveryRequest, version string, resources []types.ResourceWithTTL) *RawResponse {
	cachedRes := []*cachedResource{}
	for _, res := range resources {
		newRes := newCachedResource(GetResourceName(res.Resource), res.Resource, version)
		newRes.ttl = res.TTL
		cachedRes = append(cachedRes, newRes)
	}
	return &RawResponse{
		Request:   req,
		Version:   version,
		resources: cachedRes,
	}
}

func NewTestRawDeltaResponse(req *discovery.DeltaDiscoveryRequest, version string, resources []types.ResourceWithTTL, removedResources []string, nextVersionMap map[string]string) *RawDeltaResponse {
	cachedRes := []*cachedResource{}
	for _, res := range resources {
		name := GetResourceName(res.Resource)
		newRes := newCachedResource(name, res.Resource, nextVersionMap[name])
		newRes.ttl = res.TTL
		cachedRes = append(cachedRes, newRes)
	}
	return &RawDeltaResponse{
		DeltaRequest:      req,
		SystemVersionInfo: version,
		resources:         cachedRes,
		removedResources:  removedResources,
		returnedResources: nextVersionMap,
	}
}

// GetDiscoveryResponse performs the marshaling the first time its called and uses the cached response subsequently.
// This is necessary because the marshaled response does not change across the calls.
// This caching behavior is important in high throughput scenarios because grpc marshaling has a cost and it drives the cpu utilization under load.
func (r *RawResponse) GetDiscoveryResponse() (*discovery.DiscoveryResponse, error) {
	marshaledResponse := r.marshaledResponse.Load()
	if marshaledResponse != nil {
		return marshaledResponse, nil
	}

	marshaledResources := make([]*anypb.Any, 0, len(r.resources))
	for _, resource := range r.resources {
		marshaledResource, err := r.marshalTTLResource(resource)
		if err != nil {
			return nil, fmt.Errorf("processing %s: %w", GetResourceName(resource.resource), err)
		}
		marshaledResources = append(marshaledResources, marshaledResource)
	}

	marshaledResponse = &discovery.DiscoveryResponse{
		VersionInfo: r.Version,
		Resources:   marshaledResources,
		TypeUrl:     r.GetRequest().GetTypeUrl(),
	}
	r.marshaledResponse.Store(marshaledResponse)

	return marshaledResponse, nil
}

// GetRawResources is used internally within go-control-plane. Its interface and content may change.
func (r *RawResponse) GetRawResources() []types.ResourceWithTTL {
	resources := make([]types.ResourceWithTTL, 0, len(r.resources))
	for _, res := range r.resources {
		resources = append(resources, types.ResourceWithTTL{Resource: res.resource, TTL: res.ttl})
	}
	return resources
}

func (r *RawResponse) GetReturnedResources() map[string]string {
	return r.returnedResources
}

// GetDeltaDiscoveryResponse performs the marshaling the first time its called and uses the cached response subsequently.
// We can do this because the marshaled response does not change across the calls.
// This caching behavior is important in high throughput scenarios because grpc marshaling has a cost and it drives the cpu utilization under load.
func (r *RawDeltaResponse) GetDeltaDiscoveryResponse() (*discovery.DeltaDiscoveryResponse, error) {
	marshaledResponse := r.marshaledResponse.Load()
	if marshaledResponse != nil {
		return marshaledResponse, nil
	}

	marshaledResources := make([]*discovery.Resource, 0, len(r.resources))
	for _, resource := range r.resources {
		version, err := resource.getResourceVersion()
		if err != nil {
			return nil, fmt.Errorf("processing version of %s: %w", resource.name, err)
		}
		res := &discovery.Resource{
			Name:    resource.name,
			Version: version,
		}
		if resource.ttl != nil {
			res.Ttl = durationpb.New(*resource.ttl)
		}
		// A heartbeat carries only the name, the version and the TTL.
		if !r.Heartbeat {
			marshaledResource, err := resource.getMarshaledResource()
			if err != nil {
				return nil, fmt.Errorf("processing %s: %w", resource.name, err)
			}
			res.Resource = &anypb.Any{
				TypeUrl: r.GetDeltaRequest().GetTypeUrl(),
				Value:   marshaledResource,
			}
		}
		marshaledResources = append(marshaledResources, res)
	}

	marshaledResponse = &discovery.DeltaDiscoveryResponse{
		Resources:         marshaledResources,
		RemovedResources:  r.removedResources,
		TypeUrl:           r.GetDeltaRequest().GetTypeUrl(),
		SystemVersionInfo: r.SystemVersionInfo,
	}
	r.marshaledResponse.Store(marshaledResponse)

	return marshaledResponse, nil
}

// GetRawResources is used internally within go-control-plane. Its interface and content may change.
func (r *RawDeltaResponse) GetRawResources() []types.ResourceWithTTL {
	resources := make([]types.ResourceWithTTL, 0, len(r.resources))
	for _, res := range r.resources {
		resources = append(resources, types.ResourceWithTTL{Resource: res.resource, TTL: res.ttl})
	}
	return resources
}

// GetRequest returns the original Discovery Request.
func (r *RawResponse) GetRequest() *discovery.DiscoveryRequest {
	return r.Request
}

func (r *RawResponse) GetContext() context.Context {
	return r.Ctx
}

// GetDeltaRequest returns the original DeltaRequest.
func (r *RawDeltaResponse) GetDeltaRequest() *discovery.DeltaDiscoveryRequest {
	return r.DeltaRequest
}

// GetVersion returns the response version.
//
// Deprecated: use GetResponseVersion instead.
func (r *RawResponse) GetVersion() (string, error) {
	return r.GetResponseVersion(), nil
}

// GetResponseVersion returns the response version.
func (r *RawResponse) GetResponseVersion() string {
	return r.Version
}

// GetSystemVersion returns the raw SystemVersion.
//
// Deprecated: use GetResponseVersion instead.
func (r *RawDeltaResponse) GetSystemVersion() (string, error) {
	return r.GetResponseVersion(), nil
}

// GetResponseVersion returns the response version.
func (r *RawDeltaResponse) GetResponseVersion() string {
	return r.SystemVersionInfo
}

// GetNextVersionMap returns the version map which consists of updated version mappings after this response is applied.
// See GetReturnedResources for when the result is valid.
//
// Deprecated: use GetReturnedResources instead.
func (r *RawDeltaResponse) GetNextVersionMap() map[string]string {
	return r.GetReturnedResources()
}

// GetReturnedResources returns the version map which consists of updated version mappings after this response is applied.
// Each call returns the same map. The caller must not change it.
//
// If the returned snapshot of the subscription is a value that the cache made, the first call
// builds the map from the map of the subscription. The result depends on the subscription at
// that time:
//   - If the subscription did not change after the cache made this response, the result is
//     the map after this response.
//   - If the subscription changed, the result applies the changes of this response to the
//     changed map. For example, a name that the client unsubscribed from is not in the
//     result, unless this response sends that name.
//
// Call this method only on the goroutine that owns the subscription. After the first call,
// the result does not change.
func (r *RawDeltaResponse) GetReturnedResources() map[string]string {
	r.buildReturned.Do(func() {
		if r.baseReturned == nil {
			return
		}
		r.returnedResources = applyReturnedChanges(r.baseReturned, r.removedResources, r.updated)
		// Do not keep the map of the subscription alive.
		r.baseReturned = nil
	})
	return r.returnedResources
}

// applyReturnedChanges returns a new map that holds known without the names in removed,
// and with the versions in updated. It does not change its arguments. ApplyReturnedResources
// of stream.Subscription follows the same rule, in the same order.
func applyReturnedChanges(known map[string]string, removed []string, updated map[string]string) map[string]string {
	returned := make(map[string]string, len(known)+len(updated))
	maps.Copy(returned, known)
	for _, name := range removed {
		delete(returned, name)
	}
	maps.Copy(returned, updated)
	return returned
}

// ReturnedResourcesChanges returns the changes that this response makes to the returned
// resources of the client, and the returned snapshot. ok is false if the response does not have
// this information. If ok is false, use GetReturnedResources. The caller must not change updated or removed.
//
// updated and removed can be empty. snapshot can be nil. To record the response, call
// ApplyReturnedResources on the subscription with these values.
func (r *RawDeltaResponse) ReturnedResourcesChanges() (updated map[string]string, removed []string, snapshot any, ok bool) {
	return r.updated, r.removedResources, r.returnedSnapshot, r.hasChangeSet
}

func (r *RawDeltaResponse) GetContext() context.Context {
	return r.Ctx
}

var deltaResourceTypeURL = "type.googleapis.com/" + string(proto.MessageName(&discovery.Resource{}))

func (r *RawResponse) marshalTTLResource(resource *cachedResource) (*anypb.Any, error) {
	buildResource := func() (*anypb.Any, error) {
		marshaled, err := resource.getMarshaledResource()
		if err != nil {
			return nil, fmt.Errorf("marshaling: %w", err)
		}
		return &anypb.Any{
			TypeUrl: r.GetRequest().GetTypeUrl(),
			Value:   marshaled,
		}, nil
	}

	if resource.ttl == nil {
		return buildResource()
	}

	wrappedResource := &discovery.Resource{
		Name: GetResourceName(resource.resource),
		Ttl:  durationpb.New(*resource.ttl),
	}

	if !r.Heartbeat {
		rsrc, err := buildResource()
		if err != nil {
			return nil, err
		}
		wrappedResource.Resource = rsrc
	}

	marshaled, err := MarshalResource(wrappedResource)
	if err != nil {
		return nil, fmt.Errorf("marshaling discovery resource: %w", err)
	}

	return &anypb.Any{
		TypeUrl: deltaResourceTypeURL,
		Value:   marshaled,
	}, nil
}

// GetDiscoveryResponse returns the final passthrough Discovery Response.
func (r *PassthroughResponse) GetDiscoveryResponse() (*discovery.DiscoveryResponse, error) {
	return r.DiscoveryResponse, nil
}

func (r *PassthroughResponse) GetReturnedResources() map[string]string {
	return r.ReturnedResources
}

// GetDeltaDiscoveryResponse returns the final passthrough Delta Discovery Response.
func (r *DeltaPassthroughResponse) GetDeltaDiscoveryResponse() (*discovery.DeltaDiscoveryResponse, error) {
	return r.DeltaDiscoveryResponse, nil
}

// GetRequest returns the original Discovery Request.
func (r *PassthroughResponse) GetRequest() *discovery.DiscoveryRequest {
	return r.Request
}

// GetDeltaRequest returns the original Delta Discovery Request.
func (r *DeltaPassthroughResponse) GetDeltaRequest() *discovery.DeltaDiscoveryRequest {
	return r.DeltaRequest
}

// GetVersion returns the response version.
//
// Deprecated: use GetResponseVersion instead.
func (r *PassthroughResponse) GetVersion() (string, error) {
	discoveryResponse, _ := r.GetDiscoveryResponse()
	if discoveryResponse != nil {
		return discoveryResponse.GetVersionInfo(), nil
	}
	return "", errors.New("DiscoveryResponse is nil")
}

// GetResponseVersion returns the response version, or empty if not set.
func (r *PassthroughResponse) GetResponseVersion() string {
	discoveryResponse, _ := r.GetDiscoveryResponse()
	if discoveryResponse != nil {
		return discoveryResponse.GetVersionInfo()
	}
	return ""
}

func (r *PassthroughResponse) GetContext() context.Context {
	return r.ctx
}

// GetSystemVersion returns the response version.
//
// Deprecated: use GetResponseVersion instead.
func (r *DeltaPassthroughResponse) GetSystemVersion() (string, error) {
	deltaDiscoveryResponse, _ := r.GetDeltaDiscoveryResponse()
	if deltaDiscoveryResponse != nil {
		return deltaDiscoveryResponse.GetSystemVersionInfo(), nil
	}
	return "", errors.New("DeltaDiscoveryResponse is nil")
}

// GetResponseVersion returns the response version, or empty if not set.
func (r *DeltaPassthroughResponse) GetResponseVersion() string {
	deltaDiscoveryResponse, _ := r.GetDeltaDiscoveryResponse()
	if deltaDiscoveryResponse != nil {
		return deltaDiscoveryResponse.GetSystemVersionInfo()
	}
	return ""
}

// GetNextVersionMap returns the version map from a DeltaPassthroughResponse.
//
// Deprecated: use GetReturnedResources instead.
func (r *DeltaPassthroughResponse) GetNextVersionMap() map[string]string {
	return r.NextVersionMap
}

// GetReturnedResources returns the version map from a DeltaPassthroughResponse.
func (r *DeltaPassthroughResponse) GetReturnedResources() map[string]string {
	return r.NextVersionMap
}

func (r *DeltaPassthroughResponse) GetContext() context.Context {
	return r.ctx
}
