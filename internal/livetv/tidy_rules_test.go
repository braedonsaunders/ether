package livetv

import "testing"

func tidyPair(t *testing.T, o Options) (*Service, Channel, Channel) {
	t.Helper()
	s := testService(t, o)
	if _, err := s.ImportSource(t.Context(), Source{ID: "local", Name: "Local", Playlist: m3uFixture("a=UK| Willow HD", "b=US| Bay HD")}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Channels(t.Context())
	if err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
	if rows[0].GuideID != "a" {
		rows[0], rows[1] = rows[1], rows[0]
	}
	return s, rows[0], rows[1]
}
func tidyHome(t *testing.T, s *Service, cs ...Channel) tidyRequest {
	t.Helper()
	g := OwnerGroup{ID: "home", Name: "Home"}
	for _, c := range cs {
		g.Channels = append(g.Channels, c.ID)
	}
	if err := s.SaveOwnerGroups(t.Context(), []OwnerGroup{g}); err != nil {
		t.Fatal(err)
	}
	return tidyRequest{Action: "clean", Groups: []tidyGroup{{OwnerGroupID: g.ID}}}
}
func TestTidyRestoreAllBindsRules(t *testing.T) {
	s, a, b := tidyPair(t, Options{})
	all := tidyRequest{Action: "clean", All: true}
	applyGroupRule(t, s, all)
	all.Restore = true
	all.Revision = tidyCall(t, s, "preview", all, 200).Revision
	applyGroupRule(t, s, tidyHome(t, s, a, b))
	tidyCall(t, s, "apply", all, 409)
	if p, err := readTidyPolicy(t.Context(), s.o.DB); err != nil || len(p.Groups) != 2 {
		t.Fatal(p, err)
	}
}
func TestTidyExcludeExistingGroup(t *testing.T) {
	s, a, b := tidyPair(t, Options{})
	home := tidyHome(t, s, b)
	applyGroupRule(t, s, home)
	applyGroupRule(t, s, tidyRequest{Action: "clean", All: true, Exclude: []string{a.ID, b.ID}})
	tidyHome(t, s, a, b)
	if got, err := s.DisplayChannel(t.Context(), a.ID); err != nil || got.Name != a.Name || !tidyFlags(got).KeepOriginal {
		t.Errorf("excluded later member %q %v", got.Name, err)
	}
	if got, err := s.DisplayChannel(t.Context(), b.ID); err != nil || got.Name != b.Name {
		t.Errorf("existing member %q %v", got.Name, err)
	}
}
func TestTidyDormantException(t *testing.T) {
	s, a, b := tidyPair(t, Options{})
	req := tidyHome(t, s, a, b)
	req.Exclude = []string{a.ID}
	applyGroupRule(t, s, req)
	tidyHome(t, s, b)
	if got, err := s.DisplayChannel(t.Context(), a.ID); err != nil || tidyFlags(got).KeepOriginal {
		t.Errorf("off-group action %v %v", got.Tidy, err)
	}

	tidyHome(t, s, a, b)
	if got, err := s.DisplayChannel(t.Context(), a.ID); err != nil || got.Name != a.Name || !tidyFlags(got).KeepOriginal {
		t.Fatal(got.Name, got.Tidy, err)
	}
}
