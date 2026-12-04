package cache

import "github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"

// The stream package cannot import this package. Its tests check here that both the
// value and the pointer form of stream.Subscription implement the interface.
var (
	_ RejectedVersionsSubscription = stream.Subscription{}
	_ RejectedVersionsSubscription = (*stream.Subscription)(nil)
)
