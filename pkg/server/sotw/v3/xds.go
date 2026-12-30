package sotw

import (
	"reflect"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"
)

// process handles a bi-di stream request.
func (s *server) process(str stream.Stream, reqCh chan *discovery.DiscoveryRequest, defaultTypeURL string) error {
	// create our streamWrapper which can be passed down to sub control loops.
	// this is useful for abstracting critical information for various types of
	// xDS resource processing.
	sw := streamWrapper{
		stream:    str,
		ID:        s.streamCount.Add(1), // increment stream count
		callbacks: s.callbacks,
		node:      &core.Node{}, // node may only be set on the first discovery request

		// a collection of stack allocated watches per request type.
		watches: newWatches(),
	}

	// cleanup once our stream has ended.
	defer sw.shutdown()

	if s.callbacks != nil {
		if err := s.callbacks.OnStreamOpen(str.Context(), sw.ID, defaultTypeURL); err != nil {
			return err
		}
	}

	// type URL is required for ADS but is implicit for xDS
	if defaultTypeURL == resource.AnyType && s.opts.Ordered {
		// When using ADS we need to order responses.
		// This is guaranteed in the xDS protocol specification
		// as ADS is required to be eventually consistent.
		// More details can be found here if interested:
		// https://www.envoyproxy.io/docs/envoy/latest/api-docs/xds_protocol#eventual-consistency-considerations

		// Trigger a different code path specifically for ADS.
		// We want resource ordering so things don't get sent before they should.
		// This is a blocking call and will exit the process function
		// on successful completion.
		s.opts.Logger.Debugf("[sotw] Switching to ordered ADS implementation for stream %d", sw.ID)
		return s.processADS(&sw, reqCh)
	}

	for {
		var done bool
		var err error
		if len(sw.watches.responders) <= 1 {
			// With at most one watch a native select is enough, which avoids
			// building reflect select cases for the common single-type stream.
			done, err = s.waitSingle(&sw, reqCh, defaultTypeURL)
		} else {
			done, err = s.waitMulti(&sw, reqCh, defaultTypeURL)
		}
		if done || err != nil {
			return err
		}
	}
}

// waitSingle waits for and handles one event on a stream with at most one watch.
// It reports done when the stream ended without error.
func (s *server) waitSingle(sw *streamWrapper, reqCh <-chan *discovery.DiscoveryRequest, defaultTypeURL string) (done bool, err error) {
	// A nil channel blocks forever, so the response case never fires without a watch.
	var response chan cache.Response
	for _, w := range sw.watches.responders {
		response = w.response
	}

	select {
	// ctx.Done() -> no further computation is needed.
	case <-s.ctx.Done():
		return true, nil
	// Handle any request inbound on the stream.
	case req, ok := <-reqCh:
		// input stream ended or failed
		if !ok {
			return true, nil
		}
		return false, s.handleRequest(sw, req, defaultTypeURL)
	case res := <-response:
		// A closed channel yields a nil res. The index a single watch has in the
		// reflect layout is kept so the error message matches what reflect.Select reported.
		return false, handleResponse(sw, res, firstWatchCase)
	}
}

// waitMulti waits for and handles one event on a stream with any number of
// watches. It reports done when the stream ended without error.
func (s *server) waitMulti(sw *streamWrapper, reqCh <-chan *discovery.DiscoveryRequest, defaultTypeURL string) (done bool, err error) {
	// Watches may have been added while the native path was waiting.
	if sw.watches.stale {
		sw.watches.recompute(s.ctx, reqCh)
	}

	// The list of select cases is laid out as described on the case constants in watches.go.
	index, value, ok := reflect.Select(sw.watches.cases)
	switch index {
	// ctx.Done() -> if we receive a value here we return
	// as no further computation is needed
	case ctxDoneCase:
		return true, nil
	// reqChCase handles any request inbound on the stream
	// and handles all initialization as needed
	case reqChCase:
		// input stream ended or failed
		if !ok {
			return true, nil
		}
		req := value.Interface().(*discovery.DiscoveryRequest)
		if err := s.handleRequest(sw, req, defaultTypeURL); err != nil {
			return false, err
		}
		if sw.watches.stale {
			// Recompute the dynamic select cases for this stream.
			sw.watches.recompute(s.ctx, reqCh)
		}
		return false, nil
	default:
		// Channel n -> these are the dynamic list of responders that correspond to the stream request typeURL
		var res cache.Response
		if ok && !value.IsNil() {
			// If a non cache.Response arrived here, there are serious issues
			res = value.Interface().(cache.Response)
		}
		return false, handleResponse(sw, res, index)
	}
}

// handleResponse sends a response received from a watch. index is the position
// of that watch in the reflect select case layout, used in the error message.
// A nil res stands for a nil value or a closed channel, both of which end the
// stream: nil is used to close the streams in the caches.
func handleResponse(sw *streamWrapper, res cache.Response, index int) error {
	if res == nil {
		// Receiver channel was closed. TODO(jpeach): probably cancel the watch or something?
		return status.Errorf(codes.Unavailable, "resource watch %d -> failed", index)
	}
	return sw.send(res)
}

// handleRequest handles a request inbound on the stream: node handling, type URL
// validation, callbacks, and (re-)creating the watch for the requested type.
// A request carrying a stale nonce is ignored and leaves the existing watch untouched.
func (s *server) handleRequest(sw *streamWrapper, req *discovery.DiscoveryRequest, defaultTypeURL string) error {
	if req == nil {
		s.opts.Logger.Debugf("[sotw] Rejecting empty request for stream %d", sw.ID)
		return status.Errorf(codes.Unavailable, "empty request")
	}

	// Only first request is guaranteed to hold node info so if it's missing, reassign.
	if req.GetNode() != nil {
		sw.node = req.GetNode()
	} else {
		req.Node = sw.node
	}

	// type URL is required for ADS but is implicit for xDS
	switch {
	case defaultTypeURL == resource.AnyType && req.GetTypeUrl() == "":
		s.opts.Logger.Debugf("[sotw] Rejecting request as missing URL for stream %d", sw.ID)
		return status.Errorf(codes.InvalidArgument, "type URL is required for ADS")
	case req.GetTypeUrl() == "":
		req.TypeUrl = defaultTypeURL
	}

	if s.callbacks != nil {
		if err := s.callbacks.OnStreamRequest(sw.stream.Context(), sw.ID, req); err != nil {
			return err
		}
	}

	typeURL := req.GetTypeUrl()
	var subscription stream.Subscription
	w, ok := sw.watches.responders[typeURL]
	if ok {
		if w.nonce != "" && req.GetResponseNonce() != w.nonce {
			// The request does not match the stream nonce, ignore it as per
			// https://www.envoyproxy.io/docs/envoy/v1.28.0/api-docs/xds_protocol#resource-updates
			// Ignore this request and wait for the next one
			// This behavior is being discussed in https://github.com/envoyproxy/envoy/issues/10363
			// as it might create a race in edge cases, but it matches the current protocol definition
			s.opts.Logger.Infof("[sotw] Skipping request as nonce is stale for type %s and stream %d", typeURL, sw.ID)
			return nil
		}

		// We found an existing watch
		// Close it to ensure the Cache will not reply to it while we modify the subscription state
		w.close()

		subscription = w.sub
		subscription.SetResourceSubscription(req.GetResourceNames())
	} else {
		s.opts.Logger.Debugf("[sotw] New subscription for type %s and stream %d", typeURL, sw.ID)
		subscription = stream.NewSotwSubscription(req.GetResourceNames(), s.opts.IsLegacyWildcardActive(typeURL))
	}

	responder := make(chan cache.Response, 1)
	cancel, err := s.cache.CreateWatch(req, subscription, responder)
	if err != nil {
		s.opts.Logger.Warnf("[sotw] Watch rejected for type %s and stream %d", typeURL, sw.ID)
		return err
	}
	sw.watches.addWatch(typeURL, &watch{
		cancel:   cancel,
		response: responder,
		sub:      subscription,
	})
	return nil
}
