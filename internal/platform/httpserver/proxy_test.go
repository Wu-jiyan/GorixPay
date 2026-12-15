package httpserver

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// TestTrustedProxyForwardsTheRealClientIP pins the wiring that makes per-IP
// brakes meaningful: the listener is loopback-only, so nginx is a trusted proxy
// and its X-Forwarded-For names the caller. Before this, ClientIP() was 127.0.0.1
// for every user — accurate to log, useless to count on.
func TestTrustedProxyForwardsTheRealClientIP(t *testing.T) {
	router := NewRouter(slog.New(slog.NewTextHandler(io.Discard, nil)), gin.TestMode, []string{"127.0.0.1"})
	router.GET("/probe", func(ctx *gin.Context) { ctx.String(http.StatusOK, ctx.ClientIP()) })

	request := httptest.NewRequest(http.MethodGet, "/probe", nil)
	request.RemoteAddr = "127.0.0.1:4321"
	request.Header.Set("X-Forwarded-For", "203.0.113.7")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if body := response.Body.String(); body != "203.0.113.7" {
		t.Fatalf("client ip = %q, want 203.0.113.7", body)
	}
}

// TestUntrustedProxyHeaderIsIgnored pins the spoofing side: with no trusted
// proxies configured, a public caller cannot invent its own address.
func TestUntrustedProxyHeaderIsIgnored(t *testing.T) {
	router := NewRouter(slog.New(slog.NewTextHandler(io.Discard, nil)), gin.TestMode, nil)
	router.GET("/probe", func(ctx *gin.Context) { ctx.String(http.StatusOK, ctx.ClientIP()) })

	request := httptest.NewRequest(http.MethodGet, "/probe", nil)
	request.RemoteAddr = "198.51.100.9:4321"
	request.Header.Set("X-Forwarded-For", "203.0.113.7")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if body := response.Body.String(); body != "198.51.100.9" {
		t.Fatalf("client ip = %q, want the socket address 198.51.100.9", body)
	}
}
