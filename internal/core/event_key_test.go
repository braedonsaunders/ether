package core

import "testing"

func TestEventKeyRange(t *testing.T) {
	seen := map[RatingKey]bool{}
	for _, id := range []string{"a:main:1", "a:main:2", "b:main:1", ""} {
		key := EventKey(id)
		if seen[key] || key != EventKey(id) {
			t.Errorf("%q has an unstable or shared key %d", id, key)
		}
		seen[key] = true
		if !key.Valid() || !key.IsEventKey() || !key.IsLocalPersonalKey() || key.IsLocalFileKey() || key.IsLocalFolderKey() || key.IsPluginKey() || key.IsTitleKey() || int64(key) >= 1<<53 {
			t.Errorf("%q has key %d outside its own range", id, key)
		}
	}
	chapter, ok := PluginChapterKey(PluginKey(PluginPartMaxSeq-1), 1)
	if !ok {
		t.Fatal("no chapter key")
	}
	for _, key := range []RatingKey{LocalKey(1), LocalKey(1 << 32), PluginKey(1), PluginKey(PluginKeyMaxSeq - 1), chapter, LocalFolderKey(1), MovieKey(1), EpisodeKey(1, 1, 1)} {
		if key.IsEventKey() {
			t.Errorf("%d reads as an event", key)
		}
	}
}
