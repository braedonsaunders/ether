package contactinfo

import (
	"context"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

func fields(problems []Problem) map[string]bool {
	out := map[string]bool{}
	for _, p := range problems {
		out[p.Field] = true
	}
	return out
}

func TestValidateAcceptsEachShape(t *testing.T) {
	for _, v := range []Viewer{
		{},
		{Email: "name@example.com"},
		{Email: "  name@example.com  "},
		{Discord: "esmail.elbob"},
		{Discord: "old_name#1234"},
		{Discord: "https://discord.gg/abcDEF12"},
		{Discord: "https://discord.com/invite/abc-def"},
		{WhatsApp: "+15551234567"},
		{WhatsApp: "+1 555 123-4567"},
		{WhatsApp: "201001234567"},
		{WhatsApp: "https://wa.me/15551234567"},
		{Telegram: "@my_name"},
		{Telegram: "https://t.me/my_name"},
		{Telegram: "https://t.me/+AbCdEf123456"},
		{Note: "Message me if something doesn't play.\nThanks!"},
		{Note: strings.Repeat("é", MaxNote)},
	} {
		if problems := Validate(v); len(problems) > 0 {
			t.Errorf("%+v: %v", v, problems)
		}
	}
}

func TestValidateRejectsUnsafeOrMalformed(t *testing.T) {
	for _, tc := range []struct {
		v     Viewer
		field string
	}{
		{Viewer{Email: "not-an-email"}, "email"},
		{Viewer{Email: "Owner <owner@example.com>"}, "email"},
		{Viewer{Email: "javascript:alert(1)@x"}, "email"},
		{Viewer{Email: strings.Repeat("a", 250) + "@example.com"}, "email"},
		{Viewer{Discord: "javascript:alert(1)"}, "discord"},
		{Viewer{Discord: "https://evil.example/invite/abc"}, "discord"},
		{Viewer{Discord: "a"}, "discord"},
		{Viewer{Discord: "<b>name</b>"}, "discord"},
		{Viewer{WhatsApp: "call me"}, "whatsapp"},
		{Viewer{WhatsApp: "+12"}, "whatsapp"},
		{Viewer{WhatsApp: "http://wa.me/15551234567"}, "whatsapp"},
		{Viewer{WhatsApp: "https://wa.me.evil.example/15551234567"}, "whatsapp"},
		{Viewer{Telegram: "my_name"}, "telegram"},
		{Viewer{Telegram: "@abc"}, "telegram"},
		{Viewer{Telegram: "https://t.me.evil.example/name"}, "telegram"},
		{Viewer{Telegram: "javascript:alert(1)"}, "telegram"},
		{Viewer{Note: strings.Repeat("x", MaxNote+1)}, "note"},
		{Viewer{Note: "bell\a"}, "note"},
	} {
		if got := fields(Validate(tc.v)); !got[tc.field] || len(got) != 1 {
			t.Errorf("%+v: want only %s, got %v", tc.v, tc.field, got)
		}
	}
}

func TestValidateOwnerOtherLink(t *testing.T) {
	ok := config.OwnerContact{OtherURL: "https://example.com/help", OtherLabel: "Help page"}
	if problems := ValidateOwner(ok); len(problems) > 0 {
		t.Fatal(problems)
	}
	for _, tc := range []struct {
		c     config.OwnerContact
		field string
	}{
		{config.OwnerContact{OtherURL: "javascript:alert(1)"}, "otherUrl"},
		{config.OwnerContact{OtherURL: "ftp://example.com"}, "otherUrl"},
		{config.OwnerContact{OtherURL: "https://user:pw@example.com"}, "otherUrl"},
		{config.OwnerContact{OtherURL: "https://" + strings.Repeat("a", MaxURL)}, "otherUrl"},
		{config.OwnerContact{OtherLabel: "Label without a link"}, "otherUrl"},
		{config.OwnerContact{OtherURL: "https://example.com", OtherLabel: strings.Repeat("x", MaxLabel+1)}, "otherLabel"},
		{config.OwnerContact{Email: "bad"}, "email"},
	} {
		if got := fields(ValidateOwner(tc.c)); !got[tc.field] || len(got) != 1 {
			t.Errorf("%+v: want only %s, got %v", tc.c, tc.field, got)
		}
	}
}

func TestPublicOwnerDropsInvalidValues(t *testing.T) {
	got := PublicOwner(config.OwnerContact{
		Email:      " owner@example.com ",
		Discord:    "javascript:alert(1)",
		OtherURL:   "javascript:alert(1)",
		OtherLabel: "Click",
		Note:       "Hi",
	})
	want := config.OwnerContact{Email: "owner@example.com", Note: "Hi"}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestStoreKeepsEachViewerSeparate(t *testing.T) {
	ctx := context.Background()
	s := &Store{DB: store.OpenTest(t)}
	alice := Viewer{Email: "alice@example.com", Telegram: "@alice_tg", Note: "Evenings"}
	if _, err := s.Set(ctx, 1, alice); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Get(ctx, 1); err != nil || got != alice {
		t.Fatalf("viewer 1: %+v %v", got, err)
	}
	if got, err := s.Get(ctx, 2); err != nil || got != (Viewer{}) {
		t.Fatalf("viewer 2 sees %+v %v", got, err)
	}
	if _, err := s.Set(ctx, 2, Viewer{Email: "nope"}); err != ErrInvalid {
		t.Fatalf("invalid details saved: %v", err)
	}
	updated := Viewer{Discord: "alice.d"}
	if _, err := s.Set(ctx, 1, updated); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get(ctx, 1); got != updated {
		t.Fatalf("update: %+v", got)
	}
	if _, err := s.Set(ctx, 1, Viewer{Note: "   "}); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM viewer_contact_info`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("blank details kept a row: %d %v", rows, err)
	}
}
