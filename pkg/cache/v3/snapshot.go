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

package cache

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"time"
	"weak"

	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
)

// Snapshot is an internally consistent snapshot of xDS resources.
// Consistency is important for the convergence as different resource types
// from the snapshot may be delivered to the proxy in arbitrary order.
//
// A Snapshot builds its VersionMap lazily. Only the lock of the cache that holds the
// snapshot protects this work. Thus, do not set a Snapshot on more than one cache
// instance. You can set it on many nodes of the same cache.
//
// Do not change a Snapshot after you pass it to SetSnapshot, or after its VersionMap
// is built. This includes the Resources, the Items maps and the VersionMap. The cache
// keeps state for a set snapshot, and a change makes that state wrong.
type Snapshot struct {
	Resources [types.UnknownType]Resources

	// VersionMap holds the current hash map of all resources in the snapshot.
	// This field should remain nil until it is used, at which point should be
	// instantiated by calling ConstructVersionMap().
	// VersionMap is only to be used with delta xDS.
	VersionMap map[string]map[string]string

	// inheritedVersions holds versions taken from a previous snapshot for resources
	// that are the very same object under the same name. ConstructVersionMap uses
	// them instead of re-hashing and then drops them.
	inheritedVersions map[string]map[string]string

	// ttlNames holds, for each type, the names of the resources that have a TTL. It is
	// nil until ConstructVersionMap runs. Heartbeats use it to skip the resources
	// without a TTL.
	ttlNames map[string][]string

	// marshaled holds the bytes encoded while hashing in ConstructVersionMap when
	// keepMarshaled is set, so a delta response doesn't encode the same resource again.
	marshaled     map[string]map[string][]byte
	keepMarshaled bool

	// changes is set on a snapshot that WithChanges returns. It describes how the
	// snapshot differs from its parent.
	changes *snapshotChanges

	// origin records how the cache built VersionMap. Every write of VersionMap in this
	// package also writes origin, next to it. A struct copy holds the origin of
	// the original, so the copy does not own the VersionMap.
	origin versionMapOrigin

	// delta holds the delta state of this snapshot. Only the snapshot that owns the state
	// changes it. When the cache finds a struct copy, deltaRef gives the copy new state
	// first.
	delta *snapshotDeltaState
}

// snapshotRef is the returned snapshot value of a snapshot. It is comparable. It is the
// only type that the cache accepts from DeltaSubscription.ReturnedSnapshot. The weak
// pointer does not keep the snapshot in memory.
type snapshotRef struct{ p weak.Pointer[Snapshot] }

// versionMapOrigin records the snapshots that a VersionMap was built for and from.
type versionMapOrigin struct {
	// builtFor is the snapshot that the VersionMap was built for.
	builtFor weak.Pointer[Snapshot]
	// builtFrom is the parent that the VersionMap was built from. It is zero if the
	// cache built the VersionMap from all resources.
	builtFrom weak.Pointer[Snapshot]
}

// snapshotDeltaState is the delta watch state of one snapshot.
type snapshotDeltaState struct {
	// owner is the snapshot that this state belongs to.
	owner weak.Pointer[Snapshot]
	// ref is a snapshotRef for owner, boxed one time so responses do not allocate.
	ref any
	// diffs holds one entry for each earlier snapshot that a node moved from to owner.
	// It has at most maxSnapshotDiffs entries, the newest last.
	diffs []snapshotDiff
}

// maxSnapshotDiffs is the number of earlier snapshots that a snapshot keeps diffs for.
// The bound keeps the memory of a snapshot small when many nodes move to it from
// different snapshots.
const maxSnapshotDiffs = 16

// snapshotDiff holds the diffs from one earlier snapshot to the snapshot that holds it.
type snapshotDiff struct {
	// prev is the deltaRef value of the earlier snapshot.
	prev any
	// names maps a type URL to the names of that type that were updated, added or removed,
	// each name one time. The slice is never nil if the cache proved the diff. A nil slice
	// means that the cache could not prove the diff.
	names map[string][]string
}

// deltaRef returns the returned snapshot value of s. If s has no state, or the state
// belongs to another snapshot because s is a struct copy, deltaRef assigns a new state
// to s. It does not change a state that another snapshot can share.
//
// Call deltaRef only while the cache holds its lock exclusively, as SetSnapshot and
// CreateDeltaWatch do.
func (s *Snapshot) deltaRef() any {
	if r := s.existingRef(); r != nil {
		return r
	}
	self := weak.Make(s)
	s.delta = &snapshotDeltaState{owner: self, ref: any(snapshotRef{p: self})}
	return s.delta.ref
}

// existingRef returns the deltaRef value that s owns, or nil if s has none. Unlike
// deltaRef, it does not write to s.
func (s *Snapshot) existingRef() any {
	if s.delta == nil || s.delta.owner != weak.Make(s) {
		return nil
	}
	return s.delta.ref
}

// ownsVersionMap reports whether the cache built the VersionMap of s for s. A struct
// copy of a snapshot does not own the VersionMap that it shares with the original.
func (s *Snapshot) ownsVersionMap() bool {
	return s.VersionMap != nil && s.origin.builtFor == weak.Make(s)
}

// storedDiff returns the diffs from the snapshot that prevRef identifies, or nil.
func (st *snapshotDeltaState) storedDiff(prevRef any) *snapshotDiff {
	for i := range st.diffs {
		if st.diffs[i].prev == prevRef {
			return &st.diffs[i]
		}
	}
	return nil
}

// storeDiff records the names of typeURL for the move from the snapshot that prevRef
// identifies. If names is nil, the entry records that the cache cannot prove the diff.
// When the state has maxSnapshotDiffs earlier snapshots, it removes the oldest one first.
func (st *snapshotDeltaState) storeDiff(prevRef any, typeURL string, names []string) {
	d := st.storedDiff(prevRef)
	if d == nil {
		if len(st.diffs) >= maxSnapshotDiffs {
			st.diffs = slices.Delete(st.diffs, 0, 1)
		}
		st.diffs = append(st.diffs, snapshotDiff{prev: prevRef, names: make(map[string][]string, 1)})
		d = &st.diffs[len(st.diffs)-1]
	}
	d.names[typeURL] = names
}

// namesOf returns the names of typeURL that the changes update or delete. It returns an
// empty slice that is not nil for a type that the changes do not touch.
func (c *snapshotChanges) namesOf(typeURL string) []string {
	if typeURL != c.typeURL {
		return []string{}
	}
	names := make([]string, 0, len(c.versions)+len(c.deleted))
	for name := range c.versions {
		names = append(names, name)
	}
	// The same name can be in deleted more than one time.
	seen := make(map[string]struct{}, len(c.deleted))
	for _, name := range c.deleted {
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		if _, updated := c.versions[name]; !updated {
			names = append(names, name)
		}
	}
	return names
}

// changedNames returns the names of typeURL that differ between prev and s, and true. It
// returns false if the cache cannot prove a diff:
//   - prev is nil or is s.
//   - prev or s does not own its VersionMap.
//   - s is a struct copy that still shares the delta state of the original.
//
// ref must be the value that s.deltaRef returned, and prevRef must be the value that
// prev.deltaRef returned. The caller must hold the lock of the cache exclusively.
//
// The function stores its result in s, so all nodes that move from prev to s share one
// diff, and a result of false is not computed again. If WithChanges made s from prev and
// the VersionMap of s was built from prev, the diff comes from the changes and costs O(m).
// Otherwise the function compares the two VersionMaps, which costs O(n).
//
// A struct copy of a snapshot shares the VersionMap and the changes of the original. The
// copy does not own that VersionMap, so a move to or from the copy has no diff. If the
// caller sets the VersionMap of the copy to nil, the cache builds a new VersionMap for the
// copy, and the copy can have a diff.
func (s *Snapshot) changedNames(ref any, prev *Snapshot, prevRef any, typeURL string) ([]string, bool) {
	if prev == nil || prevRef == nil || prev == s {
		return nil, false
	}
	// The state of a struct copy belongs to the original. ref is the value that
	// s.deltaRef returned, so s.delta.ref equals ref only when s owns the state.
	if ref == nil || s.delta == nil || s.delta.ref != ref {
		return nil, false
	}
	if d := s.delta.storedDiff(prevRef); d != nil {
		if names, ok := d.names[typeURL]; ok {
			return names, names != nil
		}
	}

	var names []string
	switch {
	case !prev.ownsVersionMap() || !s.ownsVersionMap():
		// No diff. The nil names record this.
	case s.changes != nil && s.origin.builtFrom == weak.Make(prev):
		// The build of the VersionMap from prev checked that prev is the parent in the
		// changes, and that the resources of s did not change after WithChanges.
		names = s.changes.namesOf(typeURL)
	default:
		names = diffVersions(prev.VersionMap[typeURL], s.VersionMap[typeURL])
	}
	s.delta.storeDiff(prevRef, typeURL, names)
	return names, names != nil
}

// diffVersions returns the names that have different versions in a and b, or that are in
// only one of them. The result is not nil.
func diffVersions(a, b map[string]string) []string {
	names := []string{}
	for name, v := range a {
		if bv, ok := b[name]; !ok || bv != v {
			names = append(names, name)
		}
	}
	for name := range b {
		if _, ok := a[name]; !ok {
			names = append(names, name)
		}
	}
	return names
}

// asSnapshotRef returns v as a snapshotRef. It returns false if v is nil or has another
// type.
func asSnapshotRef(v any) (snapshotRef, bool) {
	ref, ok := v.(snapshotRef)
	return ref, ok
}

// snapshotChanges describes how a snapshot that WithChanges returns differs from its
// parent. It does not change after WithChanges returns.
type snapshotChanges struct {
	// parent is the snapshot that WithChanges was called on. The reference is weak, so a
	// derived snapshot does not keep its parent in memory.
	parent weak.Pointer[Snapshot]
	// typeURL is the type URL of the changed resources. index is the position of that
	// type in Resources.
	typeURL string
	index   int
	// resources is the Resources value that WithChanges built for the changed type.
	// SetSnapshot builds the VersionMap from the parent's VersionMap only while the
	// derived snapshot still holds this Items map and this Version.
	resources Resources
	// versions holds the delta version of each updated resource, by name.
	versions map[string]string
	// marshaled holds the marshaled bytes of each updated resource, by name.
	marshaled map[string][]byte
	// deleted holds a copy of the toDelete names that WithChanges received.
	deleted []string
}

// sameItems reports whether a and b are the same map object, or are both nil. Two
// live maps have the same address only if they are the same map. The caller keeps a
// and b live during the comparison, so the result is reliable.
func sameItems(a, b map[string]types.ResourceWithTTL) bool {
	return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

// sameResources reports whether a and b have the same Version and the same Items map
// object.
func sameResources(a, b Resources) bool {
	return a.Version == b.Version && sameItems(a.Items, b.Items)
}

// WithChanges returns a new snapshot that is equal to s, except for the resources of
// type typ. It adds or replaces the resources in toUpdate, by name. It removes the
// resources named in toDelete. It sets the version of type typ to version.
// WithChanges does not change s. The new snapshot shares the Items maps of all other
// types with s.
//
// Do not change a resource after you add it to a snapshot. Also, do not write to the
// Items maps of s or of the new snapshot, because the two snapshots share these maps.
//
// WithChanges marshals and hashes only the resources in toUpdate. All other resources
// keep the delta versions of s. Thus, delta clients do not receive a resource that was
// changed in place. The cache uses these versions only when all of these conditions
// are true:
//   - You set the new snapshot with SetSnapshot on a node whose current snapshot is s.
//   - The cache built the VersionMap of s. A delta watch on the node builds it.
//   - The Resources of the new snapshot are unchanged since WithChanges returned.
//
// If a condition is false, the cache builds the VersionMap from all resources, as it
// does for a snapshot from NewSnapshot.
//
// To change several types, call WithChanges one time for each type, on the result of
// the previous call. Set each snapshot in this chain. If you set only the last
// snapshot, the cache builds the VersionMap from all resources.
//
// If a name in toDelete is not in s, WithChanges ignores it. If a name is in toUpdate
// and in toDelete, WithChanges returns an error. As with NewSnapshot, the caller must
// make sure that the resources are consistent.
func (s *Snapshot) WithChanges(typ resource.Type, version string, toUpdate []types.Resource, toDelete []string) (*Snapshot, error) {
	withTTL := make([]types.ResourceWithTTL, 0, len(toUpdate))
	for _, r := range toUpdate {
		withTTL = append(withTTL, types.ResourceWithTTL{Resource: r})
	}
	return s.WithChangesWithTTLs(typ, version, withTTL, toDelete)
}

// WithChangesWithTTLs is the same as WithChanges, for resources that have a TTL.
//
// Do not change a resource after you add it to a snapshot. Do not write to the Items
// maps of s or of the new snapshot. Unchanged resources keep the delta versions of s.
// See WithChanges for the conditions.
func (s *Snapshot) WithChangesWithTTLs(typ resource.Type, version string, toUpdate []types.ResourceWithTTL, toDelete []string) (*Snapshot, error) {
	if s == nil {
		return nil, errors.New("nil snapshot")
	}
	index := GetResponseType(typ)
	if index == types.UnknownType {
		return nil, errors.New("unknown resource type: " + typ)
	}

	changes := &snapshotChanges{
		parent:    weak.Make(s),
		typeURL:   typ,
		index:     int(index),
		versions:  make(map[string]string, len(toUpdate)),
		marshaled: make(map[string][]byte, len(toUpdate)),
		deleted:   slices.Clone(toDelete),
	}
	items := maps.Clone(s.Resources[index].Items)
	if items == nil {
		items = make(map[string]types.ResourceWithTTL, len(toUpdate))
	}
	for _, r := range toUpdate {
		if r.Resource == nil {
			return nil, errors.New("nil resource")
		}
		name := GetResourceName(r.Resource)
		v, marshaled, err := resourceVersion(r.Resource)
		if err != nil {
			return nil, fmt.Errorf("resource %q: %w", name, err)
		}
		changes.versions[name] = deltaVersion(v, r.TTL)
		changes.marshaled[name] = marshaled
		items[name] = r
	}
	for _, name := range toDelete {
		if _, updated := changes.versions[name]; updated {
			return nil, fmt.Errorf("resource %q is both updated and deleted", name)
		}
		delete(items, name)
	}

	changes.resources = Resources{Version: version, Items: items}
	child := &Snapshot{Resources: s.Resources, changes: changes}
	child.Resources[index] = changes.resources
	return child, nil
}

var _ ResourceSnapshot = &Snapshot{}

// NewSnapshot creates a snapshot from response types and a version.
// The resources map is keyed off the type URL of a resource, followed by the slice of resource objects.
func NewSnapshot(version string, resources map[resource.Type][]types.Resource) (*Snapshot, error) {
	out := Snapshot{}

	for typ, resource := range resources {
		index := GetResponseType(typ)
		if index == types.UnknownType {
			return nil, errors.New("unknown resource type: " + typ)
		}

		out.Resources[index] = NewResources(version, resource)
	}

	return &out, nil
}

// NewSnapshotWithTTLs creates a snapshot of ResourceWithTTLs.
// The resources map is keyed off the type URL of a resource, followed by the slice of resource objects.
func NewSnapshotWithTTLs(version string, resources map[resource.Type][]types.ResourceWithTTL) (*Snapshot, error) {
	out := Snapshot{}

	for typ, resource := range resources {
		index := GetResponseType(typ)
		if index == types.UnknownType {
			return nil, errors.New("unknown resource type: " + typ)
		}

		out.Resources[index] = NewResourcesWithTTL(version, resource)
	}

	return &out, nil
}

// Consistent check verifies that the dependent resources are exactly listed in the
// snapshot:
// - all EDS resources are listed by name in CDS resources
// - all SRDS/RDS resources are listed by name in LDS resources
// - all RDS resources are listed by name in SRDS resources
//
// Note that clusters and listeners are requested without name references, so
// Envoy will accept the snapshot list of clusters as-is even if it does not match
// all references found in xDS.
func (s *Snapshot) Consistent() error {
	if s == nil {
		return errors.New("nil snapshot")
	}

	referencedResources := GetAllResourceReferences(s.Resources)

	// Loop through each referenced resource.
	referencedResponseTypes := map[types.ResponseType]struct{}{
		types.Endpoint: {},
		types.Route:    {},
	}

	for idx, items := range s.Resources {
		// We only want to check resource types that are expected to be referenced by another resource type.
		// Basically, if the consistency relationship is modeled as a DAG, we only want
		// to check nodes that are expected to have edges pointing to it.
		responseType := types.ResponseType(idx)
		if _, ok := referencedResponseTypes[responseType]; ok {
			typeURL, err := GetResponseTypeURL(responseType)
			if err != nil {
				return err
			}
			referenceSet := referencedResources[typeURL]

			if len(referenceSet) != len(items.Items) {
				return fmt.Errorf("mismatched %q reference and resource lengths: len(%v) != %d",
					typeURL, referenceSet, len(items.Items))
			}

			// Check difference.
			if missing := difference(items.Items, referenceSet); len(missing) > 0 {
				return fmt.Errorf("inconsistent %q reference: missing resources %v", typeURL, missing)
			}
		}
	}

	return nil
}

// GetResources selects snapshot resources by type, returning the map of resources.
func (s *Snapshot) GetResources(typeURL resource.Type) map[string]types.Resource {
	resources := s.GetResourcesAndTTL(typeURL)
	if resources == nil {
		return nil
	}

	withoutTTL := make(map[string]types.Resource, len(resources))

	for k, v := range resources {
		withoutTTL[k] = v.Resource
	}

	return withoutTTL
}

// GetResourcesAndTTL selects snapshot resources by type, returning the map of resources and the associated TTL.
func (s *Snapshot) GetResourcesAndTTL(typeURL resource.Type) map[string]types.ResourceWithTTL {
	if s == nil {
		return nil
	}
	typ := GetResponseType(typeURL)
	if typ == types.UnknownType {
		return nil
	}
	return s.Resources[typ].Items
}

// GetVersion returns the version for a resource type.
func (s *Snapshot) GetVersion(typeURL resource.Type) string {
	if s == nil {
		return ""
	}
	typ := GetResponseType(typeURL)
	if typ == types.UnknownType {
		return ""
	}
	return s.Resources[typ].Version
}

// GetVersionMap will return the internal version map of the currently applied snapshot.
func (s *Snapshot) GetVersionMap(typeURL string) map[string]string {
	return s.VersionMap[typeURL]
}

// resourceVersion returns the content hash of r and the marshaled bytes of r. A delta
// version is this hash with the TTL of the resource (see deltaVersion). Snapshots use
// this function for all content hashes.
func resourceVersion(r types.Resource) (version string, marshaled []byte, err error) {
	marshaled, err = MarshalResource(r)
	if err != nil {
		return "", nil, err
	}
	version = HashResource(marshaled)
	if version == "" {
		return "", nil, errors.New("failed to build resource version")
	}
	return version, marshaled, nil
}

// ConstructVersionMap will construct a version map based on the current state of a snapshot.
func (s *Snapshot) ConstructVersionMap() error {
	if s == nil {
		return errors.New("missing snapshot")
	}

	// The snapshot resources never change, so no need to ever rebuild.
	if s.VersionMap != nil {
		return nil
	}

	versionMap := make(map[string]map[string]string)
	marshaled := make(map[string]map[string][]byte)
	ttlNames := make(map[string][]string)

	for i, resources := range s.Resources {
		typeURL, err := GetResponseTypeURL(types.ResponseType(i))
		if err != nil {
			return err
		}
		versions := make(map[string]string, len(resources.Items))
		versionMap[typeURL] = versions
		inherited := s.inheritedVersions[typeURL]

		for name, r := range resources.Items {
			// Record the name before the inherited versions skip the rest of the loop.
			if r.TTL != nil {
				ttlNames[typeURL] = append(ttlNames[typeURL], name)
			}
			if v, ok := inherited[name]; ok {
				versions[name] = v
				continue
			}

			v, marshaledResource, err := resourceVersion(r.Resource)
			if err != nil {
				return err
			}

			versions[name] = deltaVersion(v, r.TTL)
			if !s.keepMarshaled {
				continue
			}
			if marshaled[typeURL] == nil {
				marshaled[typeURL] = make(map[string][]byte)
			}
			marshaled[typeURL][name] = marshaledResource
		}
	}

	s.VersionMap = versionMap
	s.origin = versionMapOrigin{builtFor: weak.Make(s)}
	s.marshaled = marshaled
	s.ttlNames = ttlNames
	s.inheritedVersions = nil

	return nil
}

// buildVersionMapFromParent builds the VersionMap of s from the VersionMap of prev.
// Then the cache marshals and hashes only the resources that WithChanges updated in s.
// The work is linear in the number of resources of the changed type.
//
// The function does this only when all of these conditions are true:
//   - s is from WithChanges, and prev is the parent of s.
//   - The cache built the VersionMap of prev.
//   - The Resources of s are unchanged since WithChanges returned. For the changed
//     type, the Items map and Version are the ones that WithChanges recorded. For each
//     other type, the Items map and Version are the same as in prev.
//
// If a condition is false, the function does nothing. The cache then builds the
// VersionMap from all resources, as it does for all snapshots.
//
// An unchanged by-value copy of s also satisfies these conditions. That is correct,
// because the copy has the same Resources as s. A by-value copy of prev is not the
// parent of s, so it does not satisfy them.
//
// Call this function only while you hold the lock of the cache that builds the
// VersionMap of prev, as SetSnapshot does. The lock prevents the cache from building
// the VersionMap of prev while this function reads it.
func (s *Snapshot) buildVersionMapFromParent(prev *Snapshot) {
	if s == nil || prev == nil || s.changes == nil || s.VersionMap != nil || prev.VersionMap == nil {
		return
	}
	changes := s.changes
	if changes.parent.Value() != prev {
		return
	}
	for i := range s.Resources {
		want := prev.Resources[i]
		if i == changes.index {
			want = changes.resources
		}
		if !sameResources(s.Resources[i], want) {
			return
		}
	}

	// Verify that the VersionMap of prev is correct for s. Each resource of the changed
	// type must agree with one of these conditions:
	//   - It is the same object that prev holds under that name, and prev has a version
	//     for it.
	//   - It is an updated resource.
	// If prev has no entry or a different object, then the Resources of prev were
	// replaced after WithChanges. Then do not use the VersionMap of prev. This loop does
	// not write to a map.
	typeURL := changes.typeURL
	items := s.Resources[changes.index].Items
	prevItems := prev.Resources[changes.index].Items
	prevVersions := prev.VersionMap[typeURL]
	for name, r := range items {
		if prevRes, ok := prevItems[name]; ok && prevRes.Resource == r.Resource {
			if _, ok := prevVersions[name]; !ok {
				return
			}
			continue
		}
		if _, updated := changes.versions[name]; !updated {
			return
		}
	}

	// Copy the versions of prev, remove the deleted names, and set the updated versions.
	// maps.Clone copies all entries in one operation. This is faster than one insert for
	// each name.
	versions := maps.Clone(prevVersions)
	if versions == nil {
		versions = make(map[string]string, len(changes.versions))
	}
	for _, name := range changes.deleted {
		delete(versions, name)
	}
	maps.Copy(versions, changes.versions)
	// Each name in items is now in versions. If versions has more names, then the
	// VersionMap of prev has names that are not in the Resources of prev. Then do not use
	// the VersionMap of prev.
	if len(versions) != len(items) {
		return
	}

	versionMap := maps.Clone(prev.VersionMap)
	versionMap[typeURL] = versions
	s.VersionMap = versionMap
	s.origin = versionMapOrigin{builtFor: weak.Make(s), builtFrom: weak.Make(prev)}
	s.ttlNames = ttlNamesFromParent(prev, changes)

	if !s.keepMarshaled {
		return
	}
	// Keep only the marshaled bytes of the updated resources, as the full build does for
	// the resources that it hashes. The cache marshals other resources when a response
	// needs them. changes.marshaled does not change, so s can share it.
	s.marshaled = map[string]map[string][]byte{typeURL: changes.marshaled}
}

// ttlNamesFromParent returns the ttlNames index of a snapshot that WithChanges made from
// prev. If prev has no index, the function returns nil, which means no index. The result
// shares the slices of prev for the types that the changes do not touch. The result also
// shares the slice of the changed type if the changes add, update or remove no resource
// with a TTL. The cost is O(m+t), where m is the number of changed names and t is the
// number of names with a TTL in the changed type.
func ttlNamesFromParent(prev *Snapshot, changes *snapshotChanges) map[string][]string {
	if prev.ttlNames == nil {
		return nil
	}
	typeURL := changes.typeURL
	prevNames := prev.ttlNames[typeURL]

	var added []string
	for name := range changes.versions {
		if changes.resources.Items[name].TTL != nil {
			added = append(added, name)
		}
	}
	var deleted map[string]struct{}
	if len(prevNames) > 0 {
		deleted = make(map[string]struct{}, len(changes.deleted))
		for _, name := range changes.deleted {
			deleted[name] = struct{}{}
		}
	}
	// A name of prev that is updated or deleted leaves the old list. An updated name
	// that has a TTL joins the new list.
	gone := func(name string) bool {
		if _, ok := changes.versions[name]; ok {
			return true
		}
		_, ok := deleted[name]
		return ok
	}
	touched := len(added) > 0
	for _, name := range prevNames {
		if touched {
			break
		}
		touched = gone(name)
	}
	if !touched {
		return prev.ttlNames
	}

	names := make([]string, 0, len(prevNames)+len(added))
	for _, name := range prevNames {
		if !gone(name) {
			names = append(names, name)
		}
	}
	names = append(names, added...)
	out := maps.Clone(prev.ttlNames)
	out[typeURL] = names
	return out
}

// inheritVersions records, for each resource that is the same object under the same
// name in prev, the version prev already computed, so ConstructVersionMap can skip
// encoding and hashing it. It relies on resources never being modified once they are
// part of a snapshot.
func (s *Snapshot) inheritVersions(prev *Snapshot) {
	if s == nil || prev == nil || s == prev || s.VersionMap != nil || prev.VersionMap == nil {
		return
	}

	for i, resources := range s.Resources {
		// Every index of Resources is a known type, so the lookup can't fail.
		typeURL, _ := GetResponseTypeURL(types.ResponseType(i))
		prevItems := prev.Resources[i].Items
		prevVersions := prev.VersionMap[typeURL]
		if len(prevItems) == 0 || len(prevVersions) == 0 {
			continue
		}

		for name, r := range resources.Items {
			prevRes, sameName := prevItems[name]
			v, hasVersion := prevVersions[name]
			if !sameName || !hasVersion || prevRes.Resource != r.Resource || !sameTTL(prevRes.TTL, r.TTL) {
				continue
			}
			if s.inheritedVersions == nil {
				s.inheritedVersions = make(map[string]map[string]string)
			}
			if s.inheritedVersions[typeURL] == nil {
				s.inheritedVersions[typeURL] = make(map[string]string)
			}
			s.inheritedVersions[typeURL][name] = v
		}
	}
}

// sameTTL reports whether a and b are both unset or hold the same duration.
func sameTTL(a, b *time.Duration) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// getMarshaledResource returns the bytes encoded for name while building the version
// map, if any.
func (s *Snapshot) getMarshaledResource(typeURL, name string) []byte {
	return s.marshaled[typeURL][name]
}
