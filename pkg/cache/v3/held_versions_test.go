package cache

import "github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"

// This package imports the stream package in its tests. Thus, the stream package
// cannot import this package. This file makes sure at compile time that
// stream.Subscription and *stream.Subscription implement HeldVersionsSubscription.
var (
	_ HeldVersionsSubscription = stream.Subscription{}
	_ HeldVersionsSubscription = (*stream.Subscription)(nil)
)
