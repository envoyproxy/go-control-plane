package delta

import (
	"context"
	"iter"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	"github.com/envoyproxy/go-control-plane/pkg/log"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/config"
	"github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"
)

// Server is a wrapper interface which is meant to hold the proper stream handler for each xDS protocol.
type Server interface {
	DeltaStreamHandler(stream stream.DeltaStream, typeURL string) error
}

type Callbacks interface {
	// OnDeltaStreamOpen is called once an incremental xDS stream is open with a stream ID and the type URL (or "" for ADS).
	// Returning an error will end processing and close the stream. OnStreamClosed will still be called.
	OnDeltaStreamOpen(context.Context, int64, string) error
	// OnDeltaStreamClosed is called immediately prior to closing an xDS stream with a stream ID.
	OnDeltaStreamClosed(context.Context, int64, *core.Node)
	// OnStreamDeltaRequest is called once a request is received on a stream.
	// Returning an error will end processing and close the stream. OnStreamClosed will still be called.
	OnStreamDeltaRequest(context.Context, int64, *discovery.DeltaDiscoveryRequest) error
	// OnStreamDeltaResponse is called immediately prior to sending a response on a stream.
	OnStreamDeltaResponse(context.Context, int64, *discovery.DeltaDiscoveryRequest, *discovery.DeltaDiscoveryResponse)
}

var deltaErrorResponse = &cache.RawDeltaResponse{}

type server struct {
	cache     cache.ConfigWatcher
	callbacks Callbacks

	// total stream count for counting bi-di streams
	streamCount atomic.Int64
	ctx         context.Context

	// Local configuration flags for individual xDS implementations.
	opts config.Opts
}

// WithLogger configures the server logger. Defaults to no logging.
func WithLogger(logger log.Logger) config.XDSOption {
	return func(o *config.Opts) {
		o.Logger = logger
	}
}

// DeactivateLegacyWildcard deactivates legacy wildcard mode for all resource types.
// In legacy wildcard mode, empty requests to a stream, are treated as wildcard requests as long
// as there is no request made with resources or explicit wildcard requests on the same stream.
// When deactivated, empty requests are treated as a request with no subscriptions to any resource.
// This is recommended for when you are using the go-control-plane to serve grpc-xds clients.
// These clients never want to treat an empty request as a wildcard subscription.
func DeactivateLegacyWildcard() config.XDSOption {
	return config.DeactivateLegacyWildcard()
}

// DeactivateLegacyWildcardForTypes deactivates legacy wildcard mode for specific resource types.
// In legacy wildcard mode, empty requests to a stream, are treated as wildcard requests as long
// as there is no request made with resources or explicit wildcard requests on the same stream.
// When deactivated, empty requests are treated as a request with no subscriptions to any resource.
func DeactivateLegacyWildcardForTypes(types []string) config.XDSOption {
	return config.DeactivateLegacyWildcardForTypes(types)
}

// NewServer creates a delta xDS specific server which utilizes a ConfigWatcher and delta Callbacks.
func NewServer(ctx context.Context, cw cache.ConfigWatcher, callbacks Callbacks, opts ...config.XDSOption) Server {
	s := &server{
		cache:     cw,
		callbacks: callbacks,
		ctx:       ctx,
		opts:      config.NewOpts(),
	}

	// Parse through our options
	for _, opt := range opts {
		opt(&s.opts)
	}
	if s.opts.Logger == nil {
		// WithLogger(nil) must not make the server panic.
		s.opts.Logger = log.NewDefaultLogger()
	}

	return s
}

func (s *server) processDelta(str stream.DeltaStream, reqCh <-chan *discovery.DeltaDiscoveryRequest, defaultTypeURL string) error {
	streamID := s.streamCount.Add(1)

	// streamNonce holds a unique nonce for req-resp pairs per xDS stream.
	var streamNonce int64

	// a collection of stack allocated watches per request type
	watches := newWatches()

	node := &core.Node{}

	defer func() {
		watches.Cancel()
		if s.callbacks != nil {
			s.callbacks.OnDeltaStreamClosed(str.Context(), streamID, node)
		}
	}()

	// send sends the response part of resp. It gives the part the next stream nonce.
	send := func(resp cache.DeltaResponse, part *discovery.DeltaDiscoveryResponse) error {
		streamNonce++
		part.Nonce = strconv.FormatInt(streamNonce, 10)
		if s.callbacks != nil {
			s.callbacks.OnStreamDeltaResponse(str.Context(), streamID, resp.GetDeltaRequest(), part)
		}

		return str.Send(part)
	}

	// process a single delta response.
	//
	// The server updates the returned resources of the subscription in place only if the
	// response is a RawDeltaResponse with a change set and answers the request of the
	// latest watch. Otherwise it sets the returned resources from the response, as it does
	// for any other response. A custom ConfigWatcher can deliver a response of a canceled
	// watch. An in-place update from that response would race with the cache, which can
	// read the same map through the new watch.
	process := func(resp cache.DeltaResponse) error {
		typ := resp.GetDeltaRequest().GetTypeUrl()
		if resp == deltaErrorResponse {
			return status.Errorf(codes.Unavailable, "%s watch failed", typ)
		}

		response, err := resp.GetDeltaDiscoveryResponse()
		if err != nil {
			return err
		}

		watch := watches.deltaWatches[typ]
		heartbeat := isHeartbeat(response)
		parts := []*discovery.DeltaDiscoveryResponse{response}
		if heartbeat {
			// The client rejected a heartbeat with the probe names, but the client can
			// still hold them. The server sends these names in smaller heartbeats.
			if len(watch.probe) > 0 {
				if probed := splitHeartbeat(response, watch.probe); probed != nil {
					parts = probed
				}
			}
		} else if len(watch.probe) > 0 {
			// The answer to this response decides these names.
			for name := range resourceNames(response) {
				delete(watch.probe, name)
			}
			for _, name := range response.GetRemovedResources() {
				delete(watch.probe, name)
			}
		}
		var solo []bool
		if !heartbeat && (len(watch.solo) > 0 || len(watch.isolate) > 0) {
			parts, solo = splitUpdate(response, watch.solo, watch.isolate)
		}
		for _, part := range parts {
			if err := send(resp, part); err != nil {
				return err
			}
		}

		for i, part := range parts {
			if heartbeat {
				p := pendingResponse{nonce: part.GetNonce(), heartbeat: true, sent: make(map[string]string, len(part.GetResources()))}
				for _, r := range part.GetResources() {
					p.sent[r.GetName()] = r.GetVersion()
				}
				watch.addPending(p)
			} else if p, ok := watch.newUpdateEntry(part); ok {
				p.nonce = part.GetNonce()
				p.single = len(part.GetResources()) == 1 && len(part.GetRemovedResources()) == 0
				p.solo = solo != nil && solo[i]
				watch.addPending(p)
			}
		}
		if !heartbeat && (len(watch.solo) > 0 || len(watch.isolate) > 0) {
			// The response sends or removes these names. The answer to this response
			// decides them.
			for name := range resourceNames(response) {
				delete(watch.solo, name)
				delete(watch.isolate, name)
			}
			for _, name := range response.GetRemovedResources() {
				delete(watch.solo, name)
				delete(watch.isolate, name)
			}
		}

		raw, isRaw := resp.(*cache.RawDeltaResponse)
		answersWatch := isRaw && raw.GetDeltaRequest() == watch.request
		// A heartbeat of the cache does not change what the client holds. The returned
		// resources of the heartbeat are the map of the subscription, so the subscription
		// keeps the map and its returned snapshot. The returned versions still match that
		// snapshot.
		if !answersWatch || !raw.Heartbeat {
			applied := false
			if answersWatch {
				if updated, removed, snapshot, ok := raw.ReturnedResourcesChanges(); ok {
					watch.subscription.ApplyReturnedResources(updated, removed, snapshot)
					applied = true
				}
			}
			if !applied {
				// The response can be from a canceled watch, which the cache made before the
				// subscription changed. GetReturnedResources applies the changes of the response
				// to the current map of the subscription. The result is the state of the client
				// after the client receives the response. The result holds a name that the
				// client unsubscribed from only if this response sends that name.
				watch.subscription.SetReturnedResources(resp.GetReturnedResources())
			}
		}
		if !heartbeat {
			// The names of the response have an unanswered update now.
			watch.syncHeld()
		}
		watches.deltaWatches[typ] = watch
		return nil
	}

	// processAll purges the deltaMuxedResponses channel
	processAll := func() error {
		for {
			select {
			// We watch the multiplexed channel for incoming responses.
			case resp, more := <-watches.deltaMuxedResponses:
				if !more {
					break
				}
				if err := process(resp); err != nil {
					return err
				}
			default:
				return nil
			}
		}
	}

	if s.callbacks != nil {
		if err := s.callbacks.OnDeltaStreamOpen(str.Context(), streamID, defaultTypeURL); err != nil {
			return err
		}
	}

	for {
		select {
		case <-s.ctx.Done():
			return nil
		// We watch the multiplexed channel for incoming responses.
		case resp, more := <-watches.deltaMuxedResponses:
			// input stream ended or errored out
			if !more {
				break
			}

			if err := process(resp); err != nil {
				return err
			}
		case req, more := <-reqCh:
			// input stream ended or errored out
			if !more {
				return nil
			}

			if req == nil {
				return status.Errorf(codes.Unavailable, "empty request")
			}

			// make sure all existing responses are processed prior to new requests to avoid deadlock
			if err := processAll(); err != nil {
				return err
			}

			if s.callbacks != nil {
				if err := s.callbacks.OnStreamDeltaRequest(str.Context(), streamID, req); err != nil {
					return err
				}
			}

			// The node information might only be set on the first incoming delta discovery request, so store it here so we can
			// reset it on subsequent requests that omit it.
			if req.GetNode() != nil {
				node = req.GetNode()
			} else {
				req.Node = node
			}

			// type URL is required for ADS but is implicit for any other xDS stream
			if defaultTypeURL == resource.AnyType {
				if req.GetTypeUrl() == "" {
					return status.Errorf(codes.InvalidArgument, "type URL is required for ADS")
				}
			} else if req.GetTypeUrl() == "" {
				req.TypeUrl = defaultTypeURL
			}

			typeURL := req.GetTypeUrl()

			// cancel existing watch to (re-)request a newer version
			watch, ok := watches.deltaWatches[typeURL]
			if !ok {
				// Initialize the state of the type subscription.
				// Since there was no previous subscription, we know we're handling the first request of this type
				// so we set the initial resource versions if we have any.
				// We also set the subscription as wildcard based on its legacy meaning (no resource name sent in resource_names_subscribe).
				// If the subscription starts with this legacy mode, adding new resources will not unsubscribe from wildcard.
				// It can still be done by explicitly unsubscribing from "*"
				watch.initial = req.GetInitialResourceVersions()
				watch.subscription = stream.NewDeltaSubscription(req.GetResourceNamesSubscribe(), req.GetResourceNamesUnsubscribe(), req.GetInitialResourceVersions(), s.opts.IsLegacyWildcardActive(typeURL))
			} else {
				watch.Cancel()

				// Canceling the watch can leave a response in the channel, because the cache
				// can send it before the cancellation. Process all pending responses before
				// the subscription change. A response sets the returned resources of its
				// subscription in watches, and adds a pending entry, so read the watch
				// again. Then the subscription change applies to the versions that the
				// client knows.
				if err := processAll(); err != nil {
					return err
				}
				watch = watches.deltaWatches[typeURL]

				// Apply the answer and the subscription changes after Cancel and
				// processAll. The answer can reset returned versions, and a reset clears
				// the returned snapshot.
				if answered := watch.findPending(req.GetResponseNonce()); answered >= 0 {
					watch.answer(answered, req.GetErrorDetail() != nil, s.opts.Logger)
				}

				// Update subscription with the new requests
				watch.subscription.UpdateResourceSubscriptions(
					req.GetResourceNamesSubscribe(),
					req.GetResourceNamesUnsubscribe(),
				)
				if len(req.GetResourceNamesUnsubscribe()) > 0 {
					watch.forgetUntracked()
				}
				watch.syncHeld()
			}

			var err error
			watch.cancel, err = s.cache.CreateDeltaWatch(req, watch.subscription, watches.deltaMuxedResponses)
			if err != nil {
				return err
			}
			watch.request = req
			watches.deltaWatches[typeURL] = watch
		}
	}
}

func (s *server) DeltaStreamHandler(str stream.DeltaStream, typeURL string) error {
	// a channel for receiving incoming delta requests
	reqCh := make(chan *discovery.DeltaDiscoveryRequest)

	// we need to concurrently handle incoming requests since we kick off processDelta as a return
	go func() {
		defer close(reqCh)
		for {
			req, err := str.Recv()
			if err != nil {
				return
			}
			select {
			case reqCh <- req:
			case <-str.Context().Done():
				return
			case <-s.ctx.Done():
				return
			}
		}
	}()
	return s.processDelta(str, reqCh, typeURL)
}

// matchesAnyPrefix reports whether name starts with a key of prefixes.
func matchesAnyPrefix(prefixes map[string]struct{}, name string) bool {
	for prefix := range prefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// isTracked reports whether the subscription tracks the name. A wildcard subscription
// tracks all names. Other subscriptions track the subscribed names and the names that
// match a prefix glob subscription.
func isTracked(sub stream.Subscription, name string) bool {
	if sub.IsWildcard() {
		return true
	}
	if _, ok := sub.SubscribedResources()[name]; ok {
		return true
	}
	return matchesAnyPrefix(sub.SubscribedPrefixes(), name)
}

// hasUntracked reports whether the subscription does not track a name in names.
func hasUntracked(sub stream.Subscription, names map[string]string) bool {
	for name := range names {
		if !isTracked(sub, name) {
			return true
		}
	}
	return false
}

// splitUpdate splits an update that has names to test into parts:
//   - The other resources and the removed resources go together in the first part, if
//     there are any.
//   - Each resource with a name in solo goes in a part of its own.
//   - The resources of each isolate group go in two halves, sorted by name. A group with
//     one resource goes in one part.
//
// The second result reports, for each part, whether the part is a solo part. If the
// response has no name to test, splitUpdate returns the response and nil.
func splitUpdate(response *discovery.DeltaDiscoveryResponse, solo map[string]struct{}, isolate map[string]int) ([]*discovery.DeltaDiscoveryResponse, []bool) {
	var rest, alone []*discovery.Resource
	groups := map[int][]*discovery.Resource{}
	for _, r := range response.GetResources() {
		name := r.GetName()
		if _, ok := solo[name]; ok {
			alone = append(alone, r)
		} else if group, ok := isolate[name]; ok {
			groups[group] = append(groups[group], r)
		} else {
			rest = append(rest, r)
		}
	}
	if len(alone) == 0 && len(groups) == 0 {
		return []*discovery.DeltaDiscoveryResponse{response}, nil
	}

	var parts []*discovery.DeltaDiscoveryResponse
	var flags []bool
	add := func(resources []*discovery.Resource, removed []string, isSolo bool) {
		parts = append(parts, &discovery.DeltaDiscoveryResponse{
			SystemVersionInfo: response.GetSystemVersionInfo(),
			TypeUrl:           response.GetTypeUrl(),
			ControlPlane:      response.GetControlPlane(),
			Resources:         resources,
			RemovedResources:  removed,
		})
		flags = append(flags, isSolo)
	}
	if len(rest) > 0 || len(response.GetRemovedResources()) > 0 {
		add(rest, response.GetRemovedResources(), false)
	}
	for _, r := range alone {
		add([]*discovery.Resource{r}, nil, true)
	}
	for _, group := range slices.Sorted(maps.Keys(groups)) {
		resources := groups[group]
		slices.SortFunc(resources, func(a, b *discovery.Resource) int {
			return strings.Compare(a.GetName(), b.GetName())
		})
		middle := len(resources) / 2
		if middle == 0 {
			add(resources, nil, false)
			continue
		}
		add(resources[:middle], nil, false)
		add(resources[middle:], nil, false)
	}
	return parts, flags
}

// splitHeartbeat splits a heartbeat that has probe names. The first part has the other
// names, if there are any. The probe names follow: each group of the probe set that is in
// the heartbeat goes in halves, sorted by name. splitHeartbeat returns nil if the
// heartbeat has no probe name.
func splitHeartbeat(response *discovery.DeltaDiscoveryResponse, probe map[string]int) []*discovery.DeltaDiscoveryResponse {
	var others []*discovery.Resource
	groups := map[int][]*discovery.Resource{}
	for _, r := range response.GetResources() {
		if group, ok := probe[r.GetName()]; ok {
			groups[group] = append(groups[group], r)
		} else {
			others = append(others, r)
		}
	}
	if len(groups) == 0 {
		return nil
	}

	var parts []*discovery.DeltaDiscoveryResponse
	add := func(resources []*discovery.Resource) {
		parts = append(parts, &discovery.DeltaDiscoveryResponse{
			SystemVersionInfo: response.GetSystemVersionInfo(),
			TypeUrl:           response.GetTypeUrl(),
			ControlPlane:      response.GetControlPlane(),
			Resources:         resources,
		})
	}
	if len(others) > 0 {
		slices.SortFunc(others, func(a, b *discovery.Resource) int {
			return strings.Compare(a.GetName(), b.GetName())
		})
		add(others)
	}
	for _, group := range slices.Sorted(maps.Keys(groups)) {
		resources := groups[group]
		slices.SortFunc(resources, func(a, b *discovery.Resource) int {
			return strings.Compare(a.GetName(), b.GetName())
		})
		middle := len(resources) / 2
		if middle == 0 {
			add(resources)
			continue
		}
		add(resources[:middle])
		add(resources[middle:])
	}
	return parts
}

// isHeartbeat reports whether the response has at least one resource, and no resource
// has a body or aliases.
func isHeartbeat(response *discovery.DeltaDiscoveryResponse) bool {
	resources := response.GetResources()
	if len(resources) == 0 {
		return false
	}
	for _, r := range resources {
		if r.GetResource() != nil || len(r.GetAliases()) > 0 {
			return false
		}
	}
	return true
}

// resourceNames returns the names of the resources in the response.
func resourceNames(response *discovery.DeltaDiscoveryResponse) iter.Seq[string] {
	return func(yield func(string) bool) {
		for _, r := range response.GetResources() {
			if !yield(r.GetName()) {
				return
			}
		}
	}
}
