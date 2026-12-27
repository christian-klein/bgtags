package handlers

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/christian-klein/bgtags/internal/config"
	"github.com/christian-klein/bgtags/internal/database"
)

// When the identity provider is down, /login must say so (503) instead of
// silently redirecting home, and must keep retrying on later requests.
func TestLoginReportsUnavailableProviderAndRetries(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "test.db"), "")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "starting", http.StatusServiceUnavailable)
	}))
	defer idp.Close()

	cfg := &config.Config{
		OIDCEnabled:      true,
		OIDCIssuerURL:    idp.URL,
		OIDCClientID:     "client",
		OIDCClientSecret: "secret",
		OIDCRedirectURL:  "http://localhost/auth/callback",
	}
	h, err := New(db, cfg, "../../templates")
	if err != nil {
		t.Fatalf("new handler: %v", err)
	}

	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		h.HandleLogin(rec, httptest.NewRequest(http.MethodGet, "/login", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("attempt %d: want 503, got %d", i, rec.Code)
		}
	}
}
