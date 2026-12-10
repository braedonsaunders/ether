package config

// OwnerContact is how viewers can reach the server owner. Every field is
// optional; when all are empty nothing is shown to viewers. The admin API
// validates the values (internal/contactinfo) and pages render them as
// links, never as HTML.
type OwnerContact struct {
	Email string `json:"email,omitempty"`
	// Discord is a username or an invite link.
	Discord string `json:"discord,omitempty"`
	// WhatsApp is a phone number (digits, optional leading +) or a wa.me link.
	WhatsApp string `json:"whatsapp,omitempty"`
	// Telegram is an @name or a t.me link.
	Telegram string `json:"telegram,omitempty"`
	// OtherURL is one free http(s) link, shown with OtherLabel.
	OtherURL   string `json:"otherUrl,omitempty"`
	OtherLabel string `json:"otherLabel,omitempty"`
	// Note is a short message for viewers, at most 280 characters.
	Note string `json:"note,omitempty"`
}
