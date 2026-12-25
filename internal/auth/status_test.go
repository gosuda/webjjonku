package auth

import (
	"testing"
	"time"

	"gosuda.org/webjjonku/internal/config"
)

// Sign-out ends the tokens and keeps the registrations, so a registered app is signed in
// only while one of its tokens works. The refresh token lives longer than the access token.
func TestStatusCountsTheAppsThatAreSignedIn(t *testing.T) {
	t.Parallel()
	e, err := NewEngine(Options{ConfigDir: t.TempDir(), Profile: "work", AuthConfig: config.Default().Auth})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	later, past := time.Now().Add(time.Hour), time.Now().Add(-time.Hour)
	for _, id := range []string{"never", "both", "refresh", "expired", "revoked", "rotated"} {
		e.state.Clients[id] = &ClientRecord{ClientID: id}
	}
	for id, tok := range map[string]*TokenRecord{
		"1": {ClientID: "both", ExpiresAt: later}, "2": {ClientID: "both", ExpiresAt: later},
		"3": {ClientID: "refresh", ExpiresAt: past}, "4": {ClientID: "expired", ExpiresAt: past},
		"5": {ClientID: "revoked", ExpiresAt: later, Revoked: true},
	} {
		e.state.AccessTokens[id] = tok
	}
	for id, tok := range map[string]*RefreshRecord{
		"1": {ClientID: "both", ExpiresAt: later}, "2": {ClientID: "refresh", ExpiresAt: later},
		"3": {ClientID: "expired", ExpiresAt: past}, "4": {ClientID: "revoked", ExpiresAt: later, Revoked: true},
		"5": {ClientID: "rotated", ExpiresAt: later, Rotated: true},
	} {
		e.state.RefreshTokens[id] = tok
	}
	if st := e.Status(); st.SignedInClients != 2 || st.ActiveClients != 6 {
		t.Fatalf("%d signed in, %d registered", st.SignedInClients, st.ActiveClients)
	}
	e.cfg.OAuthEnabled = false // the Hub refuses all of them
	if st := e.Status(); st.SignedInClients != 0 {
		t.Fatalf("without the approval page: %d signed in", st.SignedInClients)
	}
	e.cfg.OAuthEnabled = true
	if err := e.RevokeAll(); err != nil {
		t.Fatal(err)
	}
	if st := e.Status(); st.SignedInClients != 0 || st.ActiveClients != 6 {
		t.Fatalf("after the sign-out: %d signed in, %d registered", st.SignedInClients, st.ActiveClients)
	}
}
