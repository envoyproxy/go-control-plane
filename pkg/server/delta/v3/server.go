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
	"github.com/envoyproxy/go-control-plane/internal/clientversion"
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
func NewServer(ctx context.Context, config cache.ConfigWatcher, callbacks Callbacks, opts ...config.XDSOption) Server {
	s := &server{
		cache:     config,
		callbacks: callbacks,
		ctx:       ctx,
	}

	// Parse through our options
	for _, opt := range opts {
		opt(&s.opts)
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

	// process a single delta response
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
		var suspects []bool
		split := false
		if heartbeat {
			// The client can hold the probe names, but it rejected a heartbeat. The
			// server sends these names in smaller heartbeats.
			if len(watch.probe) > 0 {
				if probed, flags := splitHeartbeat(response, watch.probe); probed != nil {
					parts, suspects = probed, flags
				}
			}
		} else {
			if len(watch.probe) > 0 {
				// The answer to this response decides these names.
				for name := range resourceNames(response) {
					delete(watch.probe, name)
				}
				for _, name := range response.GetRemovedResources() {
					delete(watch.probe, name)
				}
			}
			// After a heartbeat NACK, the next response with resources is the
			// recovery resend. The server splits it to find the resource that the
			// client rejects. Any response that is not a heartbeat ends the wait.
			if watch.split && len(response.GetResources()) >= 2 {
				parts = splitResponse(response)
				split = true
			}
			watch.split = false
		}
		for _, part := range parts {
			if err := send(resp, part); err != nil {
				return err
			}
		}

		// Read the held versions before the next line replaces the returned resources.
		// The returned resources of resp cover all parts. If the client rejects a part,
		// the NACK resets only the names of that part.
		for i, part := range parts {
			held := heldVersions(part, watch.subscription)
			// A name that a heartbeat NACK reset has no returned version. The client can
			// still hold the version from before the reset.
			for name, version := range held {
				if version == "" {
					held[name] = watch.lost[name]
				}
			}
			if len(held) == 0 && !split {
				continue
			}
			p := pendingResponse{nonce: part.GetNonce(), held: held, heartbeat: heartbeat}
			if suspects != nil {
				p.suspect = suspects[i]
			}
			if split {
				p.part = true
				p.names = slices.Collect(resourceNames(part))
				p.removed = part.GetRemovedResources()
			}
			watch.addPending(p)
		}

		watch.subscription.SetReturnedResources(resp.GetReturnedResources())
		if !heartbeat {
			// The subscription can have held versions for these resources. This
			// response sends the resources again, so the server deletes the held
			// versions. If the client rejects this response, the NACK records them
			// again. If the response removes resources, the client holds no version
			// of them, so the server deletes their held versions too. A heartbeat
			// does not change the version that the client holds, so the server keeps
			// the held versions after a heartbeat.
			watch.subscription.ClearHeldVersions(resourceNames(response))
			watch.subscription.ClearHeldVersions(slices.Values(response.GetRemovedResources()))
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
				watch.subscription = stream.NewDeltaSubscription(req.GetResourceNamesSubscribe(), req.GetResourceNamesUnsubscribe(), req.GetInitialResourceVersions(), s.opts.IsLegacyWildcardActive(typeURL))
			} else {
				answered := watch.findPending(req.GetResponseNonce())

				watch.Cancel()

				// The changes to the subscription happen after Cancel.
				if answered >= 0 {
					nack := req.GetErrorDetail() != nil
					response := watch.answer(answered)
					switch {
					case nack:
						watch.applyNACK(response)
					case !response.heartbeat:
						// The client accepted these names, so it holds their current
						// versions.
						for name := range response.held {
							delete(watch.lost, name)
						}
						for _, name := range response.names {
							delete(watch.lost, name)
						}
					default:
						// The client accepted the heartbeat, so it holds these names.
						for name := range response.held {
							delete(watch.probe, name)
						}
					}
				}

				// Update subscription with the new requests
				watch.subscription.UpdateResourceSubscriptions(
					req.GetResourceNamesSubscribe(),
					req.GetResourceNamesUnsubscribe(),
				)
			}

			var err error
			watch.cancel, err = s.cache.CreateDeltaWatch(req, watch.subscription, watches.deltaMuxedResponses)
			if err != nil {
				return err
			}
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

// applyNACK changes the subscription after the client rejected the given response. The
// unanswered responses that the server sent after it are in w.pending.
func (w *watch) applyNACK(rejected pendingResponse) {
	if rejected.part {
		w.applyPartNACK(rejected)
		return
	}
	if !rejected.heartbeat {
		// The client rejected the response. The cache does not send an update again
		// unless its content changes (see #962). The client still holds the versions it
		// had before. The server records them, so heartbeats refresh those versions.
		//
		// A later heartbeat has a version that the client never held, so the client
		// rejects it too. The server forgets that heartbeat, and its NACK changes
		// nothing. A later update that has a name is not recorded here. Before that
		// update, the client held the version that it held before the rejected one, so
		// the server patches the held version of that update.
		w.dropHeartbeatsOf(rejected.held)
		w.subscription.RecordHeldVersions(withoutSentAgain(w.onlyTracked(rejected.held), w.pending))
		patchLater(rejected.held, w.pending)
		return
	}

	// The client rejected the heartbeat, because it does not hold at least one of its
	// versions. The server cannot tell which one. If the client no longer tracks a name
	// of the heartbeat, it can have rejected the heartbeat for that name, so the server
	// changes nothing. The next heartbeat omits that name.
	if hasUntracked(w.subscription, rejected.held) {
		return
	}
	// The later updates decide their own names, so the server leaves them out. The
	// answer to such an update records or resets the name.
	held := withoutSentAgain(rejected.held, w.pending)
	for name := range rejected.held {
		if _, ok := held[name]; !ok {
			delete(w.probe, name)
		}
	}
	if rejected.suspect {
		// The part has only names that the client can hold. If it has several names, they
		// form a new group in the probe set, and the next heartbeat splits that group in
		// halves. If it has one name, the client rejects that name: it expired on the
		// client, and the client rejects its current content. The server sets its held
		// version to "", so the cache sends no heartbeat for it until the name changes.
		if len(rejected.held) == 1 {
			stop := make(map[string]string, len(held))
			for name := range held {
				stop[name] = ""
				delete(w.probe, name)
			}
			w.subscription.RecordHeldVersions(stop)
			return
		}
		w.addProbeGroup(maps.Keys(held))
		return
	}
	// A name with a held entry has a rejected update. The client can hold the held
	// version, so the server does not stop the name. It adds the name to the probe set,
	// and the next heartbeat sends it in a smaller part. For the other names, the server
	// sets the returned version to "". The cache then sends the resources again with
	// bodies, or reports them as removed.
	suspect, reset := splitHeartbeatNames(held, w.subscription.HeldVersions())
	w.addProbeGroup(slices.Values(suspect))
	w.subscription.ResetReturnedVersions(slices.Values(reset))
	// The cache sends the reset names again with their current content. If the client
	// rejects it, the client still holds the version of this heartbeat.
	for _, name := range reset {
		if rejected.held[name] == "" {
			// An earlier reset has set the returned version to "". The version before
			// that reset stays.
			continue
		}
		if w.lost == nil {
			w.lost = make(map[string]string)
		}
		w.lost[name] = rejected.held[name]
	}
	// The cache sends the reset names again. The server splits that resend.
	w.split = len(reset) > 0
}

// applyPartNACK changes the subscription after the client rejected a part of a split
// resend. The later updates decide the names that they send again, and the server skips
// names that the client no longer tracks.
//
// If the part has more than one resource, the server cannot tell which resource the
// client rejects. It resets the names of the part, and the cache sends them again. The
// server splits that resend again. If the part has one resource, the client rejects that
// resource. The server sets its held version to "", so the cache sends no heartbeat and
// no resend for it until its content changes.
func (w *watch) applyPartNACK(rejected pendingResponse) {
	names := make(map[string]string, len(rejected.names)+len(rejected.removed))
	for _, name := range rejected.names {
		names[name] = w.heldBefore(name, rejected)
	}
	for _, name := range rejected.removed {
		names[name] = ""
	}
	w.dropHeartbeatsOf(names)
	undecided := withoutSentAgain(w.onlyTracked(names), w.pending)
	if len(rejected.names) == 1 {
		// The client can hold a version of this resource, from before the resend. The
		// server records it as the held version and tests it in a heartbeat of its own. If
		// the client holds no version, the held version is "".
		for name, version := range undecided {
			w.subscription.RecordHeldVersions(map[string]string{name: version})
			if version != "" {
				w.addProbeGroup(slices.Values([]string{name}))
			}
			delete(w.lost, name)
		}
		return
	}
	w.subscription.ResetReturnedVersions(maps.Keys(undecided))
	// The reset removes the versions from the returned versions. The server keeps them.
	for name, version := range undecided {
		if _, ok := w.lost[name]; !ok && version != "" {
			if w.lost == nil {
				w.lost = make(map[string]string)
			}
			w.lost[name] = version
		}
	}
	w.split = len(undecided) > 0
}

// heldBefore returns the version that the client can hold for a resource of a rejected
// part: the version before the part, or the version before a heartbeat NACK reset it. It
// returns "" if there is none.
func (w *watch) heldBefore(name string, rejected pendingResponse) string {
	if version := rejected.held[name]; version != "" {
		return version
	}
	return w.lost[name]
}

// dropHeartbeatsOf deletes the unanswered heartbeats that have a name in held. If it
// deletes too many, the next heartbeat still finds a real expiry.
func (w *watch) dropHeartbeatsOf(held map[string]string) {
	w.pending = slices.DeleteFunc(w.pending, func(p pendingResponse) bool {
		return p.heartbeat && sharesName(p.held, held)
	})
	if len(w.pending) == 0 {
		w.pending = nil
	}
}

// sharesName reports whether a and b have a common name.
func sharesName(a, b map[string]string) bool {
	for name := range a {
		if _, ok := b[name]; ok {
			return true
		}
	}
	return false
}

// withoutSentAgain returns held without the names that an update in later has. A
// heartbeat does not send a name again. It returns held if there are no later updates.
func withoutSentAgain(held map[string]string, later []pendingResponse) map[string]string {
	if len(later) == 0 {
		return held
	}
	kept := make(map[string]string, len(held))
	for name, version := range held {
		sentAgain := slices.ContainsFunc(later, func(p pendingResponse) bool {
			_, ok := p.held[name]
			return ok && !p.heartbeat
		})
		if !sentAgain {
			kept[name] = version
		}
	}
	return kept
}

// patchLater sets the held version of each name in held to the given version in the
// first update of later that has the name. A NACK of that update patches the next one.
// The maps of later belong to the watch, so the function changes them in place.
func patchLater(held map[string]string, later []pendingResponse) {
	for name, version := range held {
		for _, p := range later {
			if _, ok := p.held[name]; ok && !p.heartbeat {
				p.held[name] = version
				break
			}
		}
	}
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

// onlyTracked returns held without the names that the subscription no longer tracks. It
// returns held if the subscription tracks all of them.
func (w *watch) onlyTracked(held map[string]string) map[string]string {
	if !hasUntracked(w.subscription, held) {
		return held
	}
	kept := make(map[string]string, len(held))
	for name, version := range held {
		if isTracked(w.subscription, name) {
			kept[name] = version
		}
	}
	return kept
}

// splitResponse splits a response in two parts. The resources of the response go to the
// parts in the order of their names. The first part gets the first half, and all removed
// resources. The function does not change the response.
func splitResponse(response *discovery.DeltaDiscoveryResponse) []*discovery.DeltaDiscoveryResponse {
	resources := slices.Clone(response.GetResources())
	slices.SortFunc(resources, func(a, b *discovery.Resource) int {
		return strings.Compare(a.GetName(), b.GetName())
	})
	middle := len(resources) / 2
	return []*discovery.DeltaDiscoveryResponse{
		{
			SystemVersionInfo: response.GetSystemVersionInfo(),
			TypeUrl:           response.GetTypeUrl(),
			ControlPlane:      response.GetControlPlane(),
			Resources:         resources[:middle],
			RemovedResources:  response.GetRemovedResources(),
		},
		{
			SystemVersionInfo: response.GetSystemVersionInfo(),
			TypeUrl:           response.GetTypeUrl(),
			ControlPlane:      response.GetControlPlane(),
			Resources:         resources[middle:],
		},
	}
}

// splitHeartbeatNames splits the names of a rejected heartbeat. A name with an entry in
// prior goes into suspect. The other names go into reset. Each result is nil if it has no
// names.
func splitHeartbeatNames(held, prior map[string]string) (suspect, reset []string) {
	for name := range held {
		if _, ok := prior[name]; ok {
			suspect = append(suspect, name)
			continue
		}
		if reset == nil {
			reset = make([]string, 0, len(held))
		}
		reset = append(reset, name)
	}
	return suspect, reset
}

// addProbeGroup adds the names as a new group to the probe set. If a name is in a group
// already, the new group replaces it.
func (w *watch) addProbeGroup(names iter.Seq[string]) {
	w.probeGroups++
	for name := range names {
		if w.probe == nil {
			w.probe = make(map[string]int)
		}
		w.probe[name] = w.probeGroups
	}
}

// splitHeartbeat splits a heartbeat that has names of probe. The first part has the other
// names, if there are any. The probe names follow: each group of the probe set that is in
// the heartbeat goes in halves, sorted by name. The second result tells for each part if
// it has only probe names. The function returns nil if the heartbeat has no probe name.
func splitHeartbeat(response *discovery.DeltaDiscoveryResponse, probe map[string]int) ([]*discovery.DeltaDiscoveryResponse, []bool) {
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
		return nil, nil
	}

	var parts []*discovery.DeltaDiscoveryResponse
	var suspect []bool
	add := func(resources []*discovery.Resource, only bool) {
		parts = append(parts, &discovery.DeltaDiscoveryResponse{
			SystemVersionInfo: response.GetSystemVersionInfo(),
			TypeUrl:           response.GetTypeUrl(),
			ControlPlane:      response.GetControlPlane(),
			Resources:         resources,
		})
		suspect = append(suspect, only)
	}
	if len(others) > 0 {
		slices.SortFunc(others, func(a, b *discovery.Resource) int {
			return strings.Compare(a.GetName(), b.GetName())
		})
		add(others, false)
	}
	for _, group := range slices.Sorted(maps.Keys(groups)) {
		resources := groups[group]
		slices.SortFunc(resources, func(a, b *discovery.Resource) int {
			return strings.Compare(a.GetName(), b.GetName())
		})
		if len(resources) == 1 {
			add(resources, true)
			continue
		}
		middle := len(resources) / 2
		add(resources[:middle], true)
		add(resources[middle:], true)
	}
	return parts, suspect
}

// heldVersions returns, for each resource with a TTL in the response, the version that
// the client holds before the response. The map is nil if no resource has a TTL.
func heldVersions(response *discovery.DeltaDiscoveryResponse, sub stream.Subscription) map[string]string {
	count := 0
	for _, r := range response.GetResources() {
		if r.GetTtl() != nil {
			count++
		}
	}
	if count == 0 {
		return nil
	}

	heldBefore, returned := sub.HeldVersions(), sub.ReturnedResources()
	held := make(map[string]string, count)
	for _, r := range response.GetResources() {
		if r.GetTtl() != nil {
			held[r.GetName()] = clientversion.Of(heldBefore, returned, r.GetName())
		}
	}
	return held
}

// isHeartbeat returns whether the response has at least one resource, and no resource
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
