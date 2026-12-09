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

	// marshaled holds the bytes encoded while hashing in ConstructVersionMap when
	// keepMarshaled is set, so a delta response doesn't encode the same resource again.
	marshaled     map[string]map[string][]byte
	keepMarshaled bool

	// changes is set on a snapshot that WithChanges returns. It describes how the
	// snapshot differs from its parent.
	changes *snapshotChanges
}

// snapshotChanges describes how a snapshot that WithChanges returns differs from its
// parent. It does not change after WithChanges returns.
type snapshotChanges struct {
	// parent is the snapshot that WithChanges was called on. The reference is weak, so a
	// derived snapshot does not keep its parent in memory.
	parent weak.Pointer[Snapshot]
	// byIndex holds the changes of each changed type, at the position of the type in
	// Resources. An entry is nil for a type that WithChanges did not change.
	byIndex [types.UnknownType]*typeChanges
}

// typeChanges describes how a derived snapshot differs from its parent in one type.
type typeChanges struct {
	// typeURL is the type URL of the changed resources.
	typeURL string
	// resources is the Resources value that WithChanges built for the type.
	// SetSnapshot builds the VersionMap from the VersionMap of the parent only while the
	// derived snapshot still holds this Items map and this Version.
	resources Resources
	// versions holds the delta version of each updated resource, by name.
	versions map[string]string
	// marshaled holds the marshaled bytes of each updated resource, by name.
	marshaled map[string][]byte
	// deleted holds a copy of the Delete names that WithChanges received.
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

// ChangeSet holds the changes to one resource type for Snapshot.WithChanges.
// WithChanges takes a map from resource type to ChangeSet.
type ChangeSet struct {
	// Version is the new version of the resource type. It must not be empty.
	// For a state-of-the-world stream, the cache compares Version with the
	// version in the request of the client. Use a new Version for each change
	// to the resource type.
	//
	// A ChangeSet that holds only a Version is valid. The state-of-the-world
	// watches of the type then get a response, under the same conditions as
	// for any new Version. Delta watches get nothing.
	Version string

	// Resources holds the resources that have no TTL, to add or replace.
	// A resource replaces the whole resource of the same name. WithChanges
	// marshals and hashes each resource to compute its delta version.
	//
	// Do not change a resource after you put it in a ChangeSet. The new
	// snapshot holds the resource. A snapshot that WithChanges derives from
	// the new snapshot shares the resource until a ChangeSet replaces or
	// deletes it.
	Resources []types.Resource

	// ResourcesWithTTL holds the resources that have a TTL, to add or
	// replace. It follows the same rules as Resources. A name must not be in
	// both Resources and ResourcesWithTTL.
	ResourcesWithTTL []types.ResourceWithTTL

	// Delete holds the names of the resources to remove. If the snapshot that
	// you call WithChanges on does not hold a name, WithChanges ignores the
	// name. A name in Delete must not also be in Resources or in
	// ResourcesWithTTL.
	Delete []string
}

// WithChanges returns a new snapshot that is equal to s, except for the resource types in
// changes. For each type in changes, it applies the ChangeSet. It adds or replaces the
// resources by name, removes the names in Delete, and sets the version of the type to
// Version. A type that is not in changes keeps its resources and its version.
//
// WithChanges does not change s. The new snapshot shares with s the Items map of each type
// that is not in changes. It also shares the Items map of each type whose ChangeSet holds
// only a Version.
//
// Do not change a resource after you add it to a snapshot. Also, do not write to the
// Items maps of s or of the new snapshot, because the two snapshots share these maps.
//
// WithChanges marshals and hashes only the resources in the ChangeSets. All other
// resources keep the delta versions of s. Thus, delta clients do not receive a resource
// that was changed in place. The cache uses these versions only when all of these
// conditions are true:
//   - You set the new snapshot with SetSnapshot on a node whose current snapshot is s.
//   - The cache built the VersionMap of s. The cache builds the VersionMap when it creates
//     a delta watch for the node. It also builds the VersionMap when you set s while the
//     node has an open delta watch.
//   - The Resources of every type in the new snapshot are unchanged since WithChanges
//     returned.
//
// If a condition is false, the cache builds the VersionMap from all resources of all
// types, as it does for a snapshot from NewSnapshot. It never builds the VersionMap from s
// for only some of the types.
//
// WithChanges returns an error in these cases:
//   - s is nil.
//   - changes is empty.
//   - A type is not a known resource type.
//   - The Version of a ChangeSet is empty.
//   - A resource is nil.
//   - A name occurs two times in Resources, or two times in ResourcesWithTTL.
//   - A name is in both Resources and ResourcesWithTTL.
//   - A name is in Delete and also in Resources or in ResourcesWithTTL.
//   - A resource does not marshal.
//
// A name that occurs two times in Delete is valid. WithChanges checks the types in sorted
// order of type URL, and the names in sorted order. So one input always gives the same
// error. As with NewSnapshot, the caller must make sure that the resources are consistent.
//
// When you set a snapshot, a state-of-the-world watch gets a response only if the version
// of its type differs from the version in the request. If a ChangeSet adds or updates an
// EDS Cluster whose ClusterLoadAssignment the client holds, also give
// resource.EndpointType a new Version. The "Update part of a snapshot" section of
// docs/cache.md gives the conditions for this rule, and the other rules for callers.
func (s *Snapshot) WithChanges(changes map[resource.Type]ChangeSet) (*Snapshot, error) {
	if s == nil {
		return nil, errors.New("nil snapshot")
	}
	if len(changes) == 0 {
		return nil, errors.New("no changes")
	}

	checked := make([]checkedChangeSet, 0, len(changes))
	for _, typeURL := range slices.Sorted(maps.Keys(changes)) {
		index := GetResponseType(typeURL)
		if index == types.UnknownType {
			return nil, fmt.Errorf("unknown resource type: %s", typeURL)
		}
		cs := changes[typeURL]
		if err := cs.validate(); err != nil {
			return nil, fmt.Errorf("type %s: %w", typeURL, err)
		}
		checked = append(checked, checkedChangeSet{typeURL: typeURL, index: index, changeSet: cs})
	}

	derived := &Snapshot{Resources: s.Resources, changes: &snapshotChanges{parent: weak.Make(s)}}
	for _, set := range checked {
		tc, err := s.deriveType(set)
		if err != nil {
			return nil, fmt.Errorf("type %s: %w", set.typeURL, err)
		}
		derived.changes.byIndex[set.index] = tc
		derived.Resources[set.index] = tc.resources
	}
	return derived, nil
}

// checkedChangeSet is the ChangeSet of one type that WithChanges checked. index is the
// position of the type in Resources.
type checkedChangeSet struct {
	typeURL   resource.Type
	index     types.ResponseType
	changeSet ChangeSet
}

// validate returns an error if c does not follow a rule that WithChanges states. It checks
// the names in sorted order.
func (c ChangeSet) validate() error {
	if c.Version == "" {
		return errors.New("empty version")
	}

	// Each name has a count in Resources, a count in ResourcesWithTTL, and a flag for Delete.
	type uses struct {
		plain, withTTL int
		deleted        bool
	}
	byName := make(map[string]*uses, len(c.Resources)+len(c.ResourcesWithTTL)+len(c.Delete))
	use := func(name string) *uses {
		u := byName[name]
		if u == nil {
			u = &uses{}
			byName[name] = u
		}
		return u
	}
	for i, r := range c.Resources {
		if r == nil {
			return fmt.Errorf("resource at index %d of Resources is nil", i)
		}
		use(GetResourceName(r)).plain++
	}
	for i, r := range c.ResourcesWithTTL {
		if r.Resource == nil {
			return fmt.Errorf("resource at index %d of ResourcesWithTTL is nil", i)
		}
		use(GetResourceName(r.Resource)).withTTL++
	}
	for _, name := range c.Delete {
		use(name).deleted = true
	}

	for _, name := range slices.Sorted(maps.Keys(byName)) {
		u := byName[name]
		switch {
		case u.plain > 1:
			return fmt.Errorf("resource %q occurs two times in Resources", name)
		case u.withTTL > 1:
			return fmt.Errorf("resource %q occurs two times in ResourcesWithTTL", name)
		case u.plain > 0 && u.withTTL > 0:
			return fmt.Errorf("resource %q is in Resources and in ResourcesWithTTL", name)
		case u.deleted && (u.plain > 0 || u.withTTL > 0):
			return fmt.Errorf("resource %q is in Delete and in Resources or ResourcesWithTTL", name)
		}
	}
	return nil
}

// deriveType returns the changes of one type. It clones the Items map of s for the type,
// applies the ChangeSet to the clone, and hashes each updated resource. A ChangeSet with
// no resources and no names to delete keeps the Items map of s. The function does not
// write to s.
func (s *Snapshot) deriveType(set checkedChangeSet) (*typeChanges, error) {
	c := set.changeSet
	updated := len(c.Resources) + len(c.ResourcesWithTTL)
	tc := &typeChanges{
		typeURL:   set.typeURL,
		versions:  make(map[string]string, updated),
		marshaled: make(map[string][]byte, updated),
		deleted:   slices.Clone(c.Delete),
	}
	items := s.Resources[set.index].Items
	if updated > 0 || len(c.Delete) > 0 {
		items = maps.Clone(items)
		if items == nil {
			items = make(map[string]types.ResourceWithTTL, updated)
		}
	}

	updates := make([]types.ResourceWithTTL, 0, updated)
	for _, r := range c.Resources {
		updates = append(updates, types.ResourceWithTTL{Resource: r})
	}
	updates = append(updates, c.ResourcesWithTTL...)
	for _, r := range updates {
		name := GetResourceName(r.Resource)
		v, marshaled, err := resourceVersion(r.Resource)
		if err != nil {
			return nil, fmt.Errorf("resource %q: %w", name, err)
		}
		tc.versions[name] = v
		tc.marshaled[name] = marshaled
		items[name] = r
	}
	for _, name := range c.Delete {
		delete(items, name)
	}

	tc.resources = Resources{Version: c.Version, Items: items}
	return tc, nil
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

// resourceVersion returns the delta version of r and the marshaled bytes of r. The
// delta version is the hash of the marshaled bytes. Snapshots use this function for
// all delta versions.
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

	for i, resources := range s.Resources {
		typeURL, err := GetResponseTypeURL(types.ResponseType(i))
		if err != nil {
			return err
		}
		versions := make(map[string]string, len(resources.Items))
		versionMap[typeURL] = versions
		inherited := s.inheritedVersions[typeURL]

		for name, r := range resources.Items {
			if v, ok := inherited[name]; ok {
				versions[name] = v
				continue
			}

			v, marshaledResource, err := resourceVersion(r.Resource)
			if err != nil {
				return err
			}

			versions[name] = v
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
	s.marshaled = marshaled
	s.inheritedVersions = nil

	return nil
}

// buildVersionMapFromParent builds the VersionMap of s from the VersionMap of prev.
// Then the cache marshals and hashes only the resources that WithChanges updated in s.
// The work is linear in the number of resources of each changed type.
//
// The function does this only when all of these conditions are true:
//   - s is from WithChanges, and prev is the parent of s.
//   - The cache built the VersionMap of prev.
//   - The Resources of s are unchanged since WithChanges returned. For each changed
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
		if tc := changes.byIndex[i]; tc != nil {
			want = tc.resources
		}
		if !sameResources(s.Resources[i], want) {
			return
		}
	}

	// Set the versions of each changed type in a copy of the VersionMap of prev. If
	// versionsFrom returns false for one type, the function returns before it writes to s.
	versionMap := maps.Clone(prev.VersionMap)
	for i, tc := range changes.byIndex {
		if tc == nil {
			continue
		}
		versions, ok := tc.versionsFrom(prev, types.ResponseType(i))
		if !ok {
			return
		}
		versionMap[tc.typeURL] = versions
	}
	s.VersionMap = versionMap

	if !s.keepMarshaled {
		return
	}
	// Keep only the marshaled bytes of the updated resources, as the full build does for
	// the resources that it hashes. The cache marshals other resources when a response
	// needs them. tc.marshaled does not change, so s can share it.
	s.marshaled = make(map[string]map[string][]byte)
	for _, tc := range changes.byIndex {
		if tc != nil {
			s.marshaled[tc.typeURL] = tc.marshaled
		}
	}
}

// versionsFrom builds the delta versions of the type of tc from the versions that prev
// holds, and returns them. index is the position of the type in Resources. It returns false
// if the VersionMap of prev is not correct for the Items map of tc. Each resource in that
// map must satisfy one of these conditions:
//   - It is the same object that prev holds under that name, and prev has a version
//     for it.
//   - It is an updated resource.
//
// If prev has no entry or a different object, then the Resources of prev were replaced
// after WithChanges. Then the caller must not use the VersionMap of prev. The function
// does not write to a map of prev.
func (tc *typeChanges) versionsFrom(prev *Snapshot, index types.ResponseType) (map[string]string, bool) {
	items := tc.resources.Items
	prevItems := prev.Resources[index].Items
	prevVersions := prev.VersionMap[tc.typeURL]
	for name, r := range items {
		if prevRes, ok := prevItems[name]; ok && prevRes.Resource == r.Resource {
			if _, ok := prevVersions[name]; !ok {
				return nil, false
			}
			continue
		}
		if _, updated := tc.versions[name]; !updated {
			return nil, false
		}
	}

	// Copy the versions of prev, remove the deleted names, and set the new versions.
	// maps.Clone copies all entries in one operation. This is faster than one insert for
	// each name.
	versions := maps.Clone(prevVersions)
	if versions == nil {
		versions = make(map[string]string, len(tc.versions))
	}
	for _, name := range tc.deleted {
		delete(versions, name)
	}
	maps.Copy(versions, tc.versions)
	// Each name in items is now in versions. If versions has more names, then the
	// VersionMap of prev has names that are not in the Resources of prev. Then the caller
	// must not use the VersionMap of prev.
	if len(versions) != len(items) {
		return nil, false
	}
	return versions, true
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
			if !sameName || !hasVersion || prevRes.Resource != r.Resource {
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

// getMarshaledResource returns the bytes encoded for name while building the version
// map, if any.
func (s *Snapshot) getMarshaledResource(typeURL, name string) []byte {
	return s.marshaled[typeURL][name]
}
