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
		changes.versions[name] = v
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

	if !s.keepMarshaled {
		return
	}
	// Keep only the marshaled bytes of the updated resources, as the full build does for
	// the resources that it hashes. The cache marshals other resources when a response
	// needs them. changes.marshaled does not change, so s can share it.
	s.marshaled = map[string]map[string][]byte{typeURL: changes.marshaled}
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
