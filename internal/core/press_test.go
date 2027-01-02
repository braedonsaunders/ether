package core

import (
	"slices"
	"testing"
)

func TestAPressKnowsWhatItTriedAndTheNextOneDoesNot(t *testing.T) {
	press := WithPress(t.Context())
	inner := WithPress(press) // a choice made further in belongs to the same press
	NoteTriedVersion(inner, "silent", false)
	NoteTriedVersion(inner, "gone", true)
	NoteTriedVersion(inner, "silent", false)
	NoteTriedVersion(inner, "gone", false) // a later passing failure does not mend it
	NoteTriedVersion(inner, "", true)
	NoteSilentCopy(inner)
	if got := TriedVersions(press); !slices.Equal(got, []string{"silent", "gone"}) || !HasSilentCopy(press) {
		t.Fatalf("this press knows %v, silent %v", got, HasSilentCopy(press))
	}
	if next := WithPress(t.Context()); len(TriedVersions(next)) > 0 || HasSilentCopy(next) {
		t.Fatal("the next press knows what the one before it tried")
	}

	if !RetryUnbrokenVersions(press) || !slices.Equal(TriedVersions(press), []string{"gone"}) {
		t.Fatalf("left out after asking again: %v", TriedVersions(press))
	}
	if RetryUnbrokenVersions(press) {
		t.Fatal("there was nothing left to ask again")
	}
	NoteTriedVersion(press, "silent", false)
	if got := TriedVersions(press); !slices.Equal(got, []string{"gone", "silent"}) {
		t.Fatalf("after it failed again: %v", got)
	}
}

func TestWithoutAPressNothingIsNoted(t *testing.T) {
	NoteTriedVersion(t.Context(), "copy", true)
	NoteSilentCopy(t.Context())
	if len(TriedVersions(t.Context())) > 0 || HasSilentCopy(t.Context()) || RetryUnbrokenVersions(t.Context()) {
		t.Fatal("something was noted")
	}
}
