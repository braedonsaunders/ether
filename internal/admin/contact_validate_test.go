package admin

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestValidateOwnerContact(t *testing.T) {
	c := config.Defaults(t.TempDir())
	c.Server.Contact = config.OwnerContact{
		Email: "owner@example.com", Discord: "https://discord.gg/abcdef", WhatsApp: "+15551234567",
		Telegram: "@owner_tg", OtherURL: "https://example.com", OtherLabel: "Status page",
		Note: "Message me if something doesn't play",
	}
	for _, e := range ValidateConfig(c) {
		if strings.HasPrefix(e.Field, "server.contact.") {
			t.Fatalf("valid contact rejected: %v", e)
		}
	}
	c.Server.Contact = config.OwnerContact{
		Email: "nope", Discord: "javascript:alert(1)", WhatsApp: "call me", Telegram: "owner",
		OtherURL: "javascript:alert(1)", Note: strings.Repeat("x", 281),
	}
	errs := ValidateConfig(c)
	for _, field := range []string{"email", "discord", "whatsapp", "telegram", "otherUrl", "note"} {
		if !hasField(errs, "server.contact."+field) {
			t.Errorf("no error for server.contact.%s: %v", field, errs)
		}
	}
}
