package livetv

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
)

// ChannelTidy records automatic changes separately from owner edits.
// A nil value is the ordinary imported channel.
type ChannelTidy struct {
	Event        *ChannelEvent `json:"event,omitempty"`
	DisplayName  string        `json:"displayName,omitempty"`
	Heading      bool          `json:"heading,omitempty"`
	CleanName    bool          `json:"cleanName,omitempty"`
	KeepOriginal bool          `json:"keepOriginal,omitempty"`
}

func automaticName(t *ChannelTidy) bool { return t != nil && t.CleanName }

// A cosmetic change must not move a channel between rule-based groups, which
// can carry different viewer rights, age ratings and app settings.
func groupRuleName(name, provider string, t *ChannelTidy) string {
	if automaticName(t) && provider != "" {
		return provider
	}
	return name
}

// projected channels are never passed to a storage or matching boundary.
func rawChannel(c Channel) Channel {
	c.labelChecked = false
	if t := c.Tidy; t != nil {
		if t.CleanName {
			c.Name, c.ProviderName = c.ProviderName, ""
		}
		c.Tidy = nil
	}
	return c
}
func tidyFlags(c Channel) ChannelTidy {
	if c.Tidy != nil {
		return *c.Tidy
	}
	return ChannelTidy{}
}

// A whole-row owner editor can be left open across an artwork or name edit.
// Only compare the editable presentation inputs, excluding transient health.
func (c Channel) presentationRevision() string {
	c = rawChannel(c)
	// A provider refresh must not invalidate a favourite-only save.
	var name, logo string
	if ownerNamed(c) {
		name = c.displayName()
	}
	if c.CustomLogo {
		logo = c.Logo
	}
	if name == "" && !c.CustomLogo {
		return "original"
	}
	return ChannelRevision([]any{c.ID, name, logo, c.CustomLogo})
}

// Merge top-level editor changes onto a fresh row. An absent property
// stays untouched, null clears a field, and lists are replaced as units.
// The caller checks this row's revision again under the channel writer.
func patchImportedChannel(current Channel, changes map[string]json.RawMessage) (Channel, error) {
	if current.Kind != "iptv" || current.SourceID == "" {
		return Channel{}, errors.New("choose an imported channel")
	}
	data, err := json.Marshal(current)
	if err != nil {
		return Channel{}, err
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(data, &fields); err != nil {
		return Channel{}, err
	}
	for k, v := range changes {
		switch k {
		case "eventSeen", "eventPrimary", "editRevision", "tidy", "id", "sourceId", "kind", "providerName":
			continue
		}
		fields[k] = v
	}
	data, err = json.Marshal(fields)
	if err != nil {
		return Channel{}, err
	}
	var c Channel
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err = d.Decode(&c); err != nil {
		return Channel{}, err
	}
	c.explicitName = changes["name"] != nil
	if changes["logo"] != nil && c.Logo == "" {
		c.CustomLogo = true
		c.LogoMatched = false
	}
	return c, nil
}

// displayName is the only label for new human-facing records. Matching
// works on rawChannel instead. Historical records keep their original text.
func (c Channel) displayName() string {
	if t := c.Tidy; t != nil && t.CleanName {
		return t.DisplayName
	}
	return c.Name
}
func (s *Service) cachedDisplayName(c Channel) string {
	if c.Tidy == nil && s != nil && s.tidyActive.Load() {
		c = s.tidyIndex.Load().show(c)
	}
	return c.displayName()
}

// Session views are shared with the player. Copy both levels before
// projecting the station name. Programme titles and saved history stay put.
func (s *Service) sessionLabel(p *core.PlaySession) *core.PlaySession {
	if p == nil || p.LiveChannel == nil || !s.tidyActive.Load() {
		return p
	}
	l := s.tidyIndex.Load()
	if l == nil {
		return p
	}
	t := l.byID[p.LiveChannel.ID]
	if !automaticName(t) {
		return p
	}
	out, ch := *p, *p.LiveChannel
	if out.TitleName == ch.Name {
		out.TitleName = t.DisplayName
	}
	ch.Name = t.DisplayName
	out.LiveChannel = &ch
	return &out
}
func (s *Service) DisplayedSessions() []*core.PlaySession {
	sessions := s.ViewingSessions()
	for i, p := range sessions {
		sessions[i] = s.sessionLabel(p)
	}
	return sessions
}
