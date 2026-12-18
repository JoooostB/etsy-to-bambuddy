package main

import (
	"html/template"
	"log/slog"
	"net/http"
)

var page = template.Must(template.New("").Parse(`<!doctype html>
<html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>etsy-to-bambuddy</title>
<style>body{font:16px/1.5 system-ui;max-width:38rem;margin:3rem auto;padding:0 1rem}input{width:100%;padding:.5rem;box-sizing:border-box}</style>
<h1>etsy-to-bambuddy</h1>
{{if .Message}}<p role="status"><strong>{{.Message}}</strong></p>{{end}}
{{if .AuthURL}}<ol>
<li><a href="{{.AuthURL}}" target="_blank" rel="noopener noreferrer">Log in at Etsy</a> and allow access.</li>
<li>Your browser then shows an error page on an address that starts with <code>{{.RedirectURI}}</code>. That is expected.</li>
<li>Copy that whole address and paste it here:
<form method="post" action="/login"><p><label>Address <input name="url" required autocomplete="off"></label></p><button>Finish</button></form></li>
</ol>{{else}}<p><a href="/login">Start a new login</a></p>{{end}}
<p><small>The term 'Etsy' is a trademark of Etsy, Inc. This application uses the Etsy API but is not endorsed or certified by Etsy, Inc.</small></p></html>`))

// newHandler serves the health check and the login page. The page has no
// authentication of its own: keep it on loopback (the default) and reach it with
// kubectl port-forward, or publish the container port on 127.0.0.1 only.
func newHandler(b *Bridge, e *Etsy, wake chan<- struct{}) http.Handler {
	render := func(w http.ResponseWriter, status int, msg, authURL string) {
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Cache-Control", "no-store")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		w.WriteHeader(status)
		_ = page.Execute(w, map[string]string{"Message": msg, "AuthURL": authURL, "RedirectURI": e.redirectURI})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		if !b.Healthy() {
			http.Error(w, "poll loop is stuck", http.StatusServiceUnavailable)
		}
	})
	mux.HandleFunc("GET /login", func(w http.ResponseWriter, _ *http.Request) {
		render(w, http.StatusOK, "", e.AuthURL())
	})
	mux.HandleFunc("POST /login", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		if err := e.FinishLogin(r.Context(), r.PostFormValue("url")); err != nil {
			slog.Error("login failed", "error", err)
			render(w, http.StatusBadRequest, "Login failed: "+err.Error(), "")
			return
		}
		slog.Info("logged in to Etsy")
		select {
		case wake <- struct{}{}:
		default:
		}
		render(w, http.StatusOK, "Logged in. Orders placed from the first login on are queued automatically.", "")
	})
	return http.NewCrossOriginProtection().Handler(mux)
}
