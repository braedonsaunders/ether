// Package signinwire defines the server-side sign-in plugin wire contract.
// Keep the types in sync with sdk/go/signin.go.
package signinwire

// SignInVerifyRequest carries credentials for one sign-in. Never record them.
type SignInVerifyRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// SignInLookupRequest checks a previously verified, immutable account ID.
type SignInLookupRequest struct {
	ExternalID string `json:"externalId"`
}

// SignInFindRequest finds one unambiguous account by its exact login name.
type SignInFindRequest struct {
	Username string `json:"username"`
}

type SignInGroup struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// SignInIdentity reports current access and effective group memberships.
type SignInIdentity struct {
	Active      bool          `json:"active"`
	ExternalID  string        `json:"externalId,omitempty"`
	DisplayName string        `json:"displayName,omitempty"`
	Email       string        `json:"email,omitempty"`
	Groups      []SignInGroup `json:"groups,omitempty"`
}

// SignInStartRequest begins a browser redirect sign-in. The plugin must send
// the browser back to CallbackURL with State in the "state" query parameter.
type SignInStartRequest struct {
	CallbackURL string `json:"callbackUrl"`
	State       string `json:"state"`
}

// SignInStartResponse names where to send the browser. Data is opaque to
// Ether: it is kept server-side for this flow only and passed to complete.
type SignInStartResponse struct {
	RedirectURL string `json:"redirectUrl"`
	Data        string `json:"data,omitempty"`
}

// SignInCompleteRequest carries the provider's answer from the callback.
// SignedOutURL is the Ether page a provider-side sign-out should return to.
type SignInCompleteRequest struct {
	CallbackURL  string            `json:"callbackUrl"`
	Query        map[string]string `json:"query"`
	Data         string            `json:"data,omitempty"`
	SignedOutURL string            `json:"signedOutUrl"`
}

// SignInCompleteResponse is the signed-in account. Cancelled reports that
// the person stopped at the provider. Username suggests a login name for a
// new viewer, and SignOutURL is where Ether sends the browser after signing
// this session out.
type SignInCompleteResponse struct {
	SignInIdentity
	Cancelled  bool   `json:"cancelled,omitempty"`
	Username   string `json:"username,omitempty"`
	SignOutURL string `json:"signOutUrl,omitempty"`
}

// SignInLogoutRequest forwards a provider's server-to-server sign-out
// notification. The plugin authenticates it.
type SignInLogoutRequest struct {
	ContentType string `json:"contentType"`
	Body        string `json:"body"`
}

// SignInLogoutResponse lists the accounts whose sessions Ether ends.
type SignInLogoutResponse struct {
	ExternalIDs []string `json:"externalIds"`
}
