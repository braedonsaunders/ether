package silo

import "testing"

func TestNextUpDropsShowsAlreadyInContinueWatching(t *testing.T) {
	sections := []any{
		map[string]any{"section_type": "continue_watching", "items": []any{
			map[string]any{"content_id": "ep-3", "series_id": "show-a"},
			map[string]any{"content_id": "movie-1"},
		}},
		map[string]any{"section_type": "next_up", "item_limit": 3, "total_count": 3, "items": []any{
			map[string]any{"content_id": "ep-4", "series_id": "show-a"},
			map[string]any{"content_id": "ep-9", "series_id": "show-b"},
			map[string]any{"content_id": "movie-1"},
		}},
	}
	dropNextUpInProgress(sections)
	next := sections[1].(map[string]any)
	items := next["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["content_id"] != "ep-9" || next["item_limit"] != 1 || next["total_count"] != 1 {
		t.Fatalf("next up = %+v", next)
	}
	if len(sections[0].(map[string]any)["items"].([]any)) != 2 {
		t.Fatal("continue watching changed")
	}
}
