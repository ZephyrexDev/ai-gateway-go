// SPDX-License-Identifier: AGPL-3.0-or-later

package adminui

import (
	_ "embed"
	"encoding/json"
	"net/http"
)

//go:embed index.html
var indexHTML []byte

// Page serves the admin UI to a signed-in admin and sends anyone else to
// sign in.
func (o *OIDC) Page(w http.ResponseWriter, r *http.Request) {
	if _, ok := o.SessionFrom(r); !ok {
		http.Redirect(w, r, "/admin/ui/login", http.StatusFound)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "default-src 'self'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; frame-ancestors 'none'")
	_, _ = w.Write(indexHTML)
}

// Me reports the signed-in admin as JSON.
func (o *OIDC) Me(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	s, ok := o.SessionFrom(r)
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"not signed in"}`))
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]string{"sub": s.Subject, "email": s.Email, "name": s.Name})
}
