// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package structs

// VisibleType defines the visibility of user and org
type VisibleType int

const (
	// VisibleTypePublic Visible for everyone
	VisibleTypePublic VisibleType = iota

	// VisibleTypeLimited Visible for every connected user
	VisibleTypeLimited

	// VisibleTypePrivate Visible only for self or admin user
	VisibleTypePrivate

	// VisibleTypeInternal is reserved for organizations belonging to an enterprise.
	VisibleTypeInternal
)

// VisibilityModes are valid also for users, teams and site defaults.
var VisibilityModes = map[VisibilityString]VisibleType{
	VisibilityStringPublic:  VisibleTypePublic,
	VisibilityStringLimited: VisibleTypeLimited,
	VisibilityStringPrivate: VisibleTypePrivate,
}

func OrgVisibilityMode(name VisibilityString) (VisibleType, bool) {
	if name == VisibilityStringInternal {
		return VisibleTypeInternal, true
	}
	mode, ok := VisibilityModes[name]
	return mode, ok
}

// IsPublic returns true if VisibleType is public
func (vt VisibleType) IsPublic() bool {
	return vt == VisibleTypePublic
}

// IsLimited returns true if VisibleType is limited
func (vt VisibleType) IsLimited() bool {
	return vt == VisibleTypeLimited
}

// IsPrivate returns true if VisibleType is private
func (vt VisibleType) IsPrivate() bool {
	return vt == VisibleTypePrivate
}

func (vt VisibleType) IsInternal() bool {
	return vt == VisibleTypeInternal
}

// String returns the visibility name used by the API.
func (vt VisibleType) String() string {
	if vt.IsInternal() {
		return string(VisibilityStringInternal)
	}
	for k, v := range VisibilityModes {
		if vt == v {
			return string(k)
		}
	}
	return ""
}

// VisibilityModeKeys returns the visibility mode names (public, limited, private)
func VisibilityModeKeys() (keys []string) {
	for k := range VisibilityModes {
		keys = append(keys, string(k))
	}
	return keys
}

// VisibilityString defines the visibility level of a user/organization/team as
// rendered in API and config payloads. The DB representation is VisibleType (int).
// swagger:enum VisibilityString
type VisibilityString string

const (
	VisibilityStringPublic   VisibilityString = "public"
	VisibilityStringLimited  VisibilityString = "limited"
	VisibilityStringPrivate  VisibilityString = "private"
	VisibilityStringInternal VisibilityString = "internal"
)
