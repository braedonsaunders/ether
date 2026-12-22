package store

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestUpdateSpaceEstimatesSeparateWorkFromOptionalCopy(t *testing.T) {
	const copyBytes = int64(8 << 30)
	const main = int64(1 << 30)
	const tmp = int64(512 << 20)
	const required = copyBytes + snapshotFreeReserve + main + tmp
	needs := []updateVolumeNeed{{"/db", "database", main}, {"/sort", "temporary", tmp}}
	copy := updateVolumeNeed{"/copy", "safety_copy", copyBytes}
	shared := func(a, b string) (bool, error) { return true, nil }
	for _, tc := range []struct {
		name, state, copyState string
		free, need, shortfall  int64
		existing, uncertain    bool
	}{
		{"exact fit", "estimated", "planned", required, required, 0, false, false},
		{"copy short by one", "estimated", "skipped_low_space", required - 1, main + tmp, 1, false, false},
		{"work short by one", "insufficient", "unknown", main + tmp - 1, main + tmp, 0, false, false},
		{"can reuse existing copy", "estimated", "existing", main + tmp, main + tmp, 0, true, false},
		{"uncertain clone or previous copy", "estimated", "unknown", main + tmp, main + tmp, 0, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usage := func(string) (int64, int64, error) { return required, tc.free, nil }
			got := measureUpdateSpace(needs, copy, tc.existing, tc.uncertain, usage, shared)
			if got.State != tc.state || got.SafetyCopy.State != tc.copyState || got.SafetyCopy.ShortfallBytes != tc.shortfall ||
				len(got.Volumes) != 1 || got.Volumes[0].RequiredBytes != tc.need {
				t.Fatalf("space estimate = %+v", got)
			}
		})
	}

	usage := func(dir string) (int64, int64, error) {
		return required, map[string]int64{"/db": main, "/sort": tmp, "/copy": copyBytes + snapshotFreeReserve}[dir], nil
	}
	separate := func(a, b string) (bool, error) { return a == b, nil }
	got := measureUpdateSpace(needs, copy, false, false, usage, separate)
	if got.State != "estimated" || got.SafetyCopy.State != "planned" || len(got.Volumes) != 3 {
		t.Fatalf("distinct volumes: %+v", got)
	}
	unknownVolume := func(a, b string) (bool, error) { return false, errors.New("unknown volume") }
	got = measureUpdateSpace(needs, copy, false, false, usage, unknownVolume)
	if got.State != "unknown" || got.SafetyCopy.State != "unknown" {
		t.Fatalf("unmeasurable identity: %+v", got)
	}
}

func TestEstimateSQLiteUpdateSpaceUsesExactReceipts(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `INSERT INTO schema_migrations(component, version) VALUES ('space_fixture',1),('space_fixture',3)`); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "ether.db")
	got := EstimateSQLiteUpdateSpace(ctx, db, path, map[string][]int{"space_fixture": {1, 3}})
	if got.State != "estimated" || got.SafetyCopy.State != "not_needed" {
		t.Fatalf("fully recorded release: %+v", got)
	}
	got = EstimateSQLiteUpdateSpace(ctx, db, path, map[string][]int{"space_fixture": {1, 2, 3}})
	if got.State != "estimated" || got.SafetyCopy.State != "planned" || got.SafetyCopy.Bytes <= 0 {
		t.Fatalf("release with an unrecorded migration: %+v", got)
	}
}
