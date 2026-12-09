package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProbeURL(t *testing.T) {
	cases := []struct {
		name       string
		handler    http.HandlerFunc
		wantAccess bool
		wantErr    bool
	}{
		{"origin answers", func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"status":"ok"}`))
		}, false, false},
		{"Cloudflare Access login redirect", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "https://team.cloudflareaccess.com/cdn-cgi/access/login/mac.example.com")
			w.WriteHeader(http.StatusFound)
		}, true, false},
		{"Cloudflare Access challenge", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("WWW-Authenticate", `Cloudflare-Access resource_metadata="x"`)
			w.WriteHeader(http.StatusUnauthorized)
		}, true, false},
		{"other redirect is not followed", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		}, false, true},
		{"origin down", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
		}, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(c.handler)
			defer srv.Close()
			access, err := probeURL(srv.URL + "/health")
			if access != c.wantAccess || (err != nil) != c.wantErr {
				t.Fatalf("access=%v err=%v, want access=%v err=%v", access, err, c.wantAccess, c.wantErr)
			}
		})
	}
}
