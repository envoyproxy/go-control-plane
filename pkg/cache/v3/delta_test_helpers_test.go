package cache

import "github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"

// applyDeltaResponse records the resources that r returns in sub, in the same way as the
// delta server does for the response of its latest watch. If r describes its changes,
// applyDeltaResponse applies them with ApplyReturnedResources and returns true. Otherwise,
// it replaces the returned resources with SetReturnedResources and returns false.
func applyDeltaResponse(sub *stream.Subscription, r DeltaResponse) bool {
	if raw, ok := r.(*RawDeltaResponse); ok {
		if updated, removed, snapshot, ok := raw.ReturnedResourcesChanges(); ok {
			sub.ApplyReturnedResources(updated, removed, snapshot)
			return true
		}
	}
	sub.SetReturnedResources(r.GetReturnedResources())
	return false
}
