package types

import (
	"time"

	"google.golang.org/protobuf/proto"
)

// Resource is the base interface for the xDS payload.
type Resource interface {
	proto.Message
}

// ResourceWithTTL is a Resource with an optional TTL.
type ResourceWithTTL struct {
	Resource Resource
	TTL      *time.Duration
}

// ResourceWithName provides a name for out-of-tree resources.
type ResourceWithName interface {
	proto.Message
	GetName() string
}

// MarshaledResource is an alias for the serialized binary array.
type MarshaledResource = []byte

// SkipFetchError is the error returned when the cache fetch is short
// circuited due to the client's version already being up-to-date.
type SkipFetchError struct{}

// Error satisfies the error interface.
func (e SkipFetchError) Error() string {
	return "skip fetch: version up to date"
}

// ResponseType enumeration of supported response types.
type ResponseType int

// NOTE: The order of this enum MATTERS!
// https://www.envoyproxy.io/docs/envoy/latest/api-docs/xds_protocol#aggregated-discovery-service
// ADS expects things to be returned in a specific order.
// See the following issue for details: https://github.com/envoyproxy/go-control-plane/issues/526
//
// A type goes after whatever makes Envoy subscribe to it, and before whatever refers to what
// it carries: endpoints follow the cluster that names them, routes follow the listener that
// names them. Place a new type by that rule rather than appending it here.
const (
	Cluster ResponseType = iota
	Endpoint
	LbEndpoint
	Listener
	// Subscribed to from a listener, and names the extension configs and route
	// configurations its own filters use, exactly as a chain inlined in a listener does.
	FilterChain
	// Subscribed to from the filters of a listener, and referred to by name from the
	// per-filter configuration of a route.
	ExtensionConfig
	Route
	ScopedRoute
	VirtualHost
	Secret
	Runtime
	RateLimitConfig
	UnknownType // token to count the total number of supported types
)
