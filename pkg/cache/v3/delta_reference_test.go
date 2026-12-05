package cache

import (
	"maps"

	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"
)

// This file holds a frozen copy of createDeltaResponse from before the cache used diffs for
// delta watches, and a model of the delta watch life cycle at that time. The differential
// test compares the responses that SnapshotCache builds from a diff with this reference.
// Do not change this file when the cache code changes.

// referenceDeltaResponse is a copy of createDeltaResponse that returns the outcome
// instead of a RawDeltaResponse. If respond is false, the cache at that commit does not
// send a response.
func referenceDeltaResponse(snapshot ResourceSnapshot, typeURL string, sub Subscription, replyIfEmpty bool) (out deltaOutcome, respond bool) {
	version := snapshot.GetVersion(typeURL)
	resources := snapshot.GetResourcesAndTTL(typeURL)
	versionMap := snapshot.GetVersionMap(typeURL)
	subscribed := sub.SubscribedResources()
	s, _ := snapshot.(*Snapshot)

	var resourcesToReturn []*cachedResource
	var deletedResources []string
	returnedResources := maps.Clone(sub.ReturnedResources())

	if sub.IsWildcard() {
		resourcesToReturn = make([]*cachedResource, 0, len(resources)+len(subscribed))
	} else {
		resourcesToReturn = make([]*cachedResource, 0, len(subscribed))
	}

	// Check if a resource was not previously returned or has changed version.
	addIfChanged := func(name string, res types.ResourceWithTTL) {
		resVersion := versionMap[name] // Version in snapshot
		knownVersion, known := returnedResources[name]
		if known && knownVersion == resVersion {
			return
		}
		cached := newCachedResourceWithTTL(name, res, version)
		if s != nil {
			if marshaled := s.getMarshaledResource(typeURL, name); marshaled != nil {
				cached = newMarshaledCachedResourceWithTTL(name, res, version, marshaled, resVersion)
			}
		}
		resourcesToReturn = append(resourcesToReturn, cached)
		returnedResources[name] = resVersion
	}

	if sub.IsWildcard() {
		for name, res := range resources {
			addIfChanged(name, res)
		}
	}

	for name := range subscribed {
		res, exist := resources[name]
		if !exist {
			continue
		}
		addIfChanged(name, res)
	}

	for name := range returnedResources {
		_, exist := resources[name]
		if !exist {
			deletedResources = append(deletedResources, name)
			delete(returnedResources, name)
			continue
		}

		if sub.IsWildcard() {
			continue
		}
		if _, watched := subscribed[name]; !watched {
			// Resource is no longer watched.
			deletedResources = append(deletedResources, name)
			delete(returnedResources, name)
		}
	}

	if len(resourcesToReturn) == 0 && len(deletedResources) == 0 && !replyIfEmpty {
		// Nothing's changed
		return deltaOutcome{}, false
	}

	return mustDeltaOutcome(&RawDeltaResponse{
		DeltaRequest:      &DeltaRequest{TypeUrl: typeURL},
		SystemVersionInfo: version,
		resources:         resourcesToReturn,
		removedResources:  deletedResources,
		returnedResources: returnedResources,
	}), true
}

// referenceDeltaClient models one delta client for one type on one node, with the watch
// life cycle of the cache at commit 450678310:
//   - A request gets a response at once if referenceDeltaResponse says so. Otherwise the
//     request opens a watch.
//   - An open watch gets a response when the node gets a snapshot, if
//     referenceDeltaResponse says so. A response closes the watch.
//   - ClearSnapshot drops the open watches of the node without a response.
type referenceDeltaClient struct {
	node    string
	typ     string
	sub     stream.Subscription
	open    bool
	nonce   string
	pending *deltaOutcome // The response that the test has not compared yet.
}

// request handles a request from the client. A request replaces an open watch. The
// snapshot is nil if the node has no snapshot.
func (c *referenceDeltaClient) request(snapshot ResourceSnapshot) {
	c.open = false
	if snapshot == nil {
		c.open = true
		return
	}
	if out, ok := referenceDeltaResponse(snapshot, c.typ, &c.sub, c.sub.IsWildcard() && c.nonce == ""); ok {
		c.receive(out)
		return
	}
	c.open = true
}

// onSnapshot handles a new snapshot for the node of the client.
func (c *referenceDeltaClient) onSnapshot(snapshot ResourceSnapshot) {
	if !c.open {
		return
	}
	if out, ok := referenceDeltaResponse(snapshot, c.typ, &c.sub, false); ok {
		c.receive(out)
	}
}

// clear drops the open watch, like ClearSnapshot does.
func (c *referenceDeltaClient) clear() {
	c.open = false
}

// receive records a response like a client does.
func (c *referenceDeltaClient) receive(out deltaOutcome) {
	c.sub.SetReturnedResources(out.returned)
	c.open = false
	c.nonce = "1"
	c.pending = &out
}
