package admin_test

import (
	"net/http"
	"testing"
)

// The owner alone confirms a loss, with an account and a set and nothing
// else. A set that is not the present one changes nothing.
func TestKeptConfirmLossRefused(t *testing.T) {
	f := newKeptFixture(t)
	for _, q := range []string{
		`INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('acct-fp-1',7)`,
		`UPDATE keep_routes SET next_due=1,first_miss_at=2 WHERE account_fp='acct-fp-1'`,
	} {
		if _, err := f.db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		token, query, body string
		status             int
		code               string
	}{
		{f.manage, "", `{"account":"deb-1","set":"another"}`, 403, "owner_required"},
		{f.read, "", `{`, 403, "admins_forbidden"},
		{"owner", "", `{`, 400, "invalid_request"},
		{"owner", "", ``, 400, "invalid_request"},
		{"owner", "", `{"account":"deb-1"}`, 400, "invalid_request"},
		{"owner", "", `{"set":"another"}`, 400, "invalid_request"},
		{"owner", "?force=1", `{"account":"deb-1","set":"another"}`, 400, "invalid_request"},
		{"owner", "", `{"account":"deb-1","set":"another"}`, 409, "changed"},
		{"owner", "", `{"account":"deb-2","set":"another"}`, 409, "changed"},
		{"owner", "", `{"account":"deb-9","set":"another"}`, 409, "changed"},
	} {
		r := req(http.MethodPost, "/ether/api/kept/confirm-loss"+tc.query, tc.body)
		r.Header.Set("Authorization", "Bearer "+tc.token)
		res, got := serve(f.h, r), map[string]any{}
		decode(t, res, &got)
		if res.Code != tc.status || keptCode(got) != tc.code {
			t.Errorf("%s%s: %d %v", tc.body, tc.query, res.Code, got)
		}
	}
	var gone, frozen int
	if err := f.db.QueryRowContext(t.Context(), `SELECT (SELECT COUNT(*) FROM keep_routes WHERE status='gone'),(SELECT COUNT(*) FROM keep_account_freezes)`).Scan(&gone, &frozen); err != nil || gone != 0 || frozen != 1 {
		t.Fatalf("%d gone, %d frozen, %v", gone, frozen, err)
	}
}
