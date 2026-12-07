package delta

import (
	"maps"
	"slices"

	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/log"
)

// Envoy answers each delta response one time, in order, with an ACK or a NACK. From these
// answers, the watch knows the version of each tracked name that the client holds. This
// version is the confirmed version:
//   - An ACK sets the confirmed version of each name in the response to the sent version.
//     It deletes the confirmed version of each removed name.
//   - A NACK changes no confirmed version, because Envoy applies nothing of a rejected
//     response.
//   - A heartbeat carries the confirmed version.

// newUpdateEntry returns the pending entry for a response that is not a heartbeat. It
// starts to track each name that the response sends with a TTL. The second result is
// false if the response has no name that the watch tracks. In that case, the answer of
// the client changes nothing.
func (w *watch) newUpdateEntry(response *discovery.DeltaDiscoveryResponse) (pendingResponse, bool) {
	// A watch without tracked names pays nothing for a response without TTLs.
	mayTrack := len(w.confirmed) > 0 || len(w.pending) > 0
	var p pendingResponse
	for _, r := range response.GetResources() {
		name := r.GetName()
		switch {
		case r.GetTtl() != nil:
			if p.sent == nil {
				p.sent = make(map[string]string)
			}
			p.sent[name] = r.GetVersion()
			w.trackFirstSend(name)
		case mayTrack && w.isTrackedName(name):
			p.forget = append(p.forget, name)
		}
	}
	if mayTrack {
		for _, name := range response.GetRemovedResources() {
			if w.isTrackedName(name) {
				p.forget = append(p.forget, name)
			}
		}
	}
	return p, len(p.sent) > 0 || len(p.forget) > 0
}

// track starts to track the name. The version argument is the version that the client
// holds, or "" if the server does not know it. If the watch already tracks the name,
// track changes nothing.
func (w *watch) track(name, version string) {
	if _, ok := w.confirmed[name]; ok {
		return
	}
	if w.confirmed == nil {
		w.confirmed = make(map[string]string)
	}
	w.confirmed[name] = version
}

// trackFirstSend starts to track a name that the stream sends with a TTL for the first
// time. If the client rejects the update, the client keeps the version that it held
// before. That version is:
//   - after a reconnect, the version in initial_resource_versions of the first request;
//   - otherwise, the returned version.
//
// The initial version has priority, because an earlier response that the client rejected
// can have changed the returned version. trackFirstSend deletes the initial version after
// it uses that version.
func (w *watch) trackFirstSend(name string) {
	if _, ok := w.confirmed[name]; ok {
		return
	}
	seed := w.subscription.ReturnedResources()[name]
	if version, ok := w.initial[name]; ok {
		seed = version
		w.dropInitial(name)
	}
	w.track(name, seed)
}

// dropInitial deletes the initial version of the name. The map belongs to the request, so
// the first change copies it. The watch releases the map when it is empty.
func (w *watch) dropInitial(name string) {
	if _, ok := w.initial[name]; !ok {
		return
	}
	if !w.initialOwned {
		w.initial = maps.Clone(w.initial)
		w.initialOwned = true
	}
	delete(w.initial, name)
	if len(w.initial) == 0 {
		w.initial, w.initialOwned = nil, false
	}
}

// isTrackedName reports whether the watch tracks the name, or has an unanswered update
// that starts to track it.
func (w *watch) isTrackedName(name string) bool {
	if _, ok := w.confirmed[name]; ok {
		return true
	}
	return slices.ContainsFunc(w.pending, func(p pendingResponse) bool {
		_, ok := p.sent[name]
		return ok && !p.heartbeat
	})
}

// answer applies the answer of the client to the response at index i of w.pending. The
// server treats each earlier response as accepted, because Envoy answers each response.
// answer drops these responses from w.pending.
func (w *watch) answer(i int, nack bool, logger log.Logger) {
	older, answered := w.pending[:i], w.pending[i]
	w.pending = w.pending[i+1:]
	if len(w.pending) == 0 {
		w.pending = nil
	}
	for _, p := range older {
		logger.Debugf("delta response %s has no answer, treat it as accepted", p.nonce)
		w.accept(p)
	}
	clear(older)
	if nack {
		w.reject(answered)
		return
	}
	w.accept(answered)
}

// accept applies an ACK. The client holds the versions that the response sent.
func (w *watch) accept(p pendingResponse) {
	if p.heartbeat {
		// The client holds all names of the heartbeat.
		for name := range p.sent {
			delete(w.probe, name)
		}
		return
	}
	for name, version := range p.sent {
		// The client can unsubscribe a name before it answers.
		if isTracked(w.subscription, name) {
			w.track(name, "")
			w.confirmed[name] = version
		}
		w.forgetRejection(name)
	}
	for _, name := range p.forget {
		delete(w.confirmed, name)
		w.forgetRejection(name)
		delete(w.probe, name)
		delete(w.solo, name)
		delete(w.isolate, name)
	}
}

// forgetRejection deletes the record of the rejected updates of the name.
func (w *watch) forgetRejection(name string) {
	delete(w.rejected, name)
	delete(w.own, name)
}

// reject applies a NACK. The confirmed versions stay. The returned versions stay at the
// sent versions, so the cache does not send the rejected content again (see #962).
func (w *watch) reject(p pendingResponse) {
	if !p.heartbeat {
		for name, version := range p.sent {
			if !isTracked(w.subscription, name) {
				continue
			}
			w.track(name, "")
			if w.rejected == nil {
				w.rejected = make(map[string]string)
			}
			w.rejected[name] = version
			if p.single {
				if w.own == nil {
					w.own = make(map[string]string)
				}
				w.own[name] = version
			}
			if p.solo {
				// The server found that the client lost the confirmed version. The
				// client rejects the current content too.
				w.confirmed[name] = ""
			}
		}
		if !p.single {
			w.isolateUnconfirmed(p)
		}
		return
	}
	w.rejectHeartbeat(p)
}

// isolateUnconfirmed starts the search for the resource that the client rejects in a
// rejected response with more than one resource. The server cannot tell which resource
// the client rejects.
//   - A name with a confirmed version stays. The client keeps that version, and the
//     cache does not send the rejected content again (see #962).
//   - A name without a confirmed version has no version to keep. The cache sends these
//     names again, and the server splits them in halves (splitUpdate).
//
// The answer to a response with one resource decides the name. An ACK confirms the name.
// A NACK stops the name until its content changes.
func (w *watch) isolateUnconfirmed(p pendingResponse) {
	inFlight := w.inFlight()
	var names []string
	for name, version := range p.sent {
		if confirmed, ok := w.confirmed[name]; !ok || confirmed != "" {
			continue
		}
		if _, ok := inFlight[name]; ok {
			// The answer to the later update decides this name.
			continue
		}
		if w.own[name] == version {
			continue
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return
	}
	w.isolateGroups++
	if w.isolate == nil {
		w.isolate = make(map[string]int, len(names))
	}
	for _, name := range names {
		w.isolate[name] = w.isolateGroups
	}
	w.subscription.ResetReturnedVersions(slices.Values(names))
}

// rejectHeartbeat applies a NACK of a heartbeat. The heartbeat has only confirmed
// versions. The client rejects such a heartbeat because a name expired, or because the
// client no longer requests a name.
//   - A name whose returned version is the confirmed version is reset. The cache sends
//     the current content of the name again. The client accepted this content before, or
//     the content is newer.
//   - A name with another returned version has a rejected update, and the client can
//     hold the confirmed version. The server tests these names in smaller heartbeats.
//
// If the heartbeat has one name, that name expired. The server sends the current content
// of the name in a response of its own. If the client rejected that content alone
// before, the server stops the heartbeats of the name until the content changes.
func (w *watch) rejectHeartbeat(p pendingResponse) {
	// If the client no longer requests a name of the heartbeat, the client can have
	// rejected the heartbeat for that name, so the server changes nothing. The next heartbeat omits
	// the name.
	if hasUntracked(w.subscription, p.sent) {
		return
	}

	inFlight := w.inFlight()
	returned := w.subscription.ReturnedResources()
	var reset, probe []string
	for name, version := range p.sent {
		// After a reconnect, the client holds names that this stream did not send. The
		// heartbeat carried the version that the client holds.
		w.track(name, version)
		if _, ok := inFlight[name]; ok {
			// The answer to the later update decides this name.
			continue
		}
		confirmed := w.confirmed[name]
		if confirmed != "" && confirmed == returned[name] && w.rejected[name] != confirmed {
			reset = append(reset, name)
			continue
		}
		probe = append(probe, name)
	}

	if len(p.sent) == 1 && len(reset)+len(probe) == 1 {
		// The client rejected a heartbeat with only this name, so the name expired.
		name := append(reset, probe...)[0]
		if own := w.own[name]; own != "" && own == returned[name] {
			// The client rejected the content of this name alone. The held version
			// "" stops the heartbeats until the content changes.
			w.confirmed[name] = ""
			delete(w.probe, name)
		} else {
			// The name can be a companion of a rejected resource. The server sends
			// the content of the name again, in a response of its own. The answer
			// of the client decides the name.
			if w.solo == nil {
				w.solo = make(map[string]struct{})
			}
			w.solo[name] = struct{}{}
			delete(w.probe, name)
			w.subscription.ResetReturnedVersions(slices.Values([]string{name}))
		}
		w.syncHeld()
		return
	}
	w.addProbeGroup(probe)
	w.subscription.ResetReturnedVersions(slices.Values(reset))
	w.syncHeld()
}

// addProbeGroup adds the names as a new group to the probe set. If a name is in a group
// already, the new group replaces it.
func (w *watch) addProbeGroup(names []string) {
	if len(names) == 0 {
		return
	}
	w.probeGroups++
	if w.probe == nil {
		w.probe = make(map[string]int, len(names))
	}
	for _, name := range names {
		w.probe[name] = w.probeGroups
	}
}

// inFlight returns the names that an unanswered update has. It is nil if there are none.
func (w *watch) inFlight() map[string]struct{} {
	var names map[string]struct{}
	for _, p := range w.pending {
		if p.heartbeat {
			continue
		}
		if names == nil {
			names = make(map[string]struct{}, len(p.sent)+len(p.forget))
		}
		for name := range p.sent {
			names[name] = struct{}{}
		}
		for _, name := range p.forget {
			names[name] = struct{}{}
		}
	}
	return names
}

// syncHeld sets the held versions of the subscription. The cache reads them to build
// heartbeats. A tracked name has a held version if the client holds a version that the
// cache does not know, or if a heartbeat of the name can be wrong:
//   - The name has an unanswered update. A heartbeat before the answer can carry a
//     version that the client does not hold. The held version is "".
//   - The confirmed version is not the returned version. The held version is the
//     confirmed version. A name with no confirmed version gets "".
//
// A tracked name that has none of these has no held version. The cache then sends a
// heartbeat if the returned version is the current version.
func (w *watch) syncHeld() {
	held := w.subscription.HeldVersions()
	if len(w.confirmed) == 0 && len(held) == 0 {
		return
	}
	returned := w.subscription.ReturnedResources()
	inFlight := w.inFlight()

	var set map[string]string
	var clearNames []string
	for name := range held {
		if _, ok := w.confirmed[name]; !ok {
			clearNames = append(clearNames, name)
		}
	}
	for name, confirmed := range w.confirmed {
		want, wanted := confirmed, confirmed != returned[name]
		if _, ok := inFlight[name]; ok {
			want, wanted = "", true
		}
		current, has := held[name]
		switch {
		case wanted && (!has || current != want):
			if set == nil {
				set = make(map[string]string)
			}
			set[name] = want
		case !wanted && has:
			clearNames = append(clearNames, name)
		}
	}
	w.subscription.RecordHeldVersions(set)
	w.subscription.ClearHeldVersions(slices.Values(clearNames))
}

// forgetUntracked deletes the confirmed versions of the names that the subscription does
// not track any more.
func (w *watch) forgetUntracked() {
	// The client holds no initial version of a name that it unsubscribed.
	for name := range w.initial {
		if !isTracked(w.subscription, name) {
			w.dropInitial(name)
		}
	}
	for name := range w.confirmed {
		if !isTracked(w.subscription, name) {
			delete(w.confirmed, name)
			w.forgetRejection(name)
			delete(w.probe, name)
			delete(w.solo, name)
			delete(w.isolate, name)
		}
	}
}
