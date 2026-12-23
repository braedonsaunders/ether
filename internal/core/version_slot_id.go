package core

import (
	"encoding/base64"
	"encoding/json"
	"strings"
)

// VersionSlotSelector is the logical identity of a configured version row.
type VersionSlotSelector struct {
	Kind     string `json:"k"`
	Height   int    `json:"h,omitempty"`
	Source   string `json:"s,omitempty"`
	Ordinal  int    `json:"n,omitempty"`
	Language string `json:"l,omitempty"`
}

func (v VersionSlotSelector) ID() string {
	b, _ := json.Marshal(v)
	return VersionSelectorPrefix + base64.RawURLEncoding.EncodeToString(b)
}

func ParseVersionSlotSelector(id string) (VersionSlotSelector, bool) {
	var v VersionSlotSelector
	if !strings.HasPrefix(id, VersionSelectorPrefix) || len(id) > 256 {
		return v, false
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(id, VersionSelectorPrefix))
	if err != nil {
		return v, false
	}
	err = json.Unmarshal(b, &v)
	return v, err == nil && v.ID() == id
}

// ConfiguredVersionPartStride reserves space for fixed selector ordinals
// in each catalogue anchor's block. The remaining kind-zero IDs serve
// stored releases and temporary Plex handles.
const (
	ConfiguredVersionPartStride int64 = 32768
	ConfiguredVersionPartEnd    int64 = 250_000_000_000_000
)

func IsConfiguredVersionPartID(id int64) bool {
	return id >= ConfiguredVersionPartStride && id < ConfiguredVersionPartEnd
}
