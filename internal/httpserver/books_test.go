package httpserver

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/flixermedia/flixer-streamer/internal/media"
	"github.com/flixermedia/flixer-streamer/internal/token"
)

func signTestBookToken(t *testing.T, secret []byte, locator token.Locator, direct bool) string {
	t.Helper()
	locBytes, err := json.Marshal(locator)
	if err != nil {
		t.Fatal(err)
	}
	key := sha256.Sum256(append([]byte("flixer-streamer:media-locator:v1\x00"), secret...))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		t.Fatal(err)
	}
	sealed := gcm.Seal(nonce, nonce, locBytes, []byte("flixer-streamer:media-locator:v1"))
	claims := token.Claims{
		Issuer:        token.Issuer,
		Audience:      token.Audience,
		Subject:       "user-1",
		UserID:        "user-1",
		MediaItemID:   "book-1",
		MediaSourceID: "source-1",
		PlaySessionID: "sess-1",
		MediaLocator:  base64.RawURLEncoding.EncodeToString(sealed),
		Direct:        direct,
		IssuedAt:      time.Now().Unix(),
		ExpiresAt:     time.Now().Add(time.Hour).Unix(),
		TokenID:       "tok-1",
	}
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payloadBytes, _ := json.Marshal(claims)
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	signing := hdr + "." + payload
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(signing))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return signing + "." + sig
}

func TestHandleBookServesRangeAndRejectsBadLocator(t *testing.T) {
	dir := t.TempDir()
	bookPath := filepath.Join(dir, "sample.epub")
	content := []byte("0123456789abcdef")
	if err := os.WriteFile(bookPath, content, 0o600); err != nil {
		t.Fatal(err)
	}
	resolver, err := media.NewResolver([]media.Root{{ID: "books", Path: dir}})
	if err != nil {
		t.Fatal(err)
	}
	secret := []byte("0123456789abcdef0123456789abcdef")
	handler := NewHandler(Options{
		Secret:   secret,
		Resolver: resolver,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	goodToken := signTestBookToken(t, secret, token.Locator{
		Type:         "book",
		RootID:       "books",
		RelativePath: "sample.epub",
	}, true)
	req := httptest.NewRequest(http.MethodGet, "/streamer/books/"+goodToken, nil)
	req.Header.Set("Range", "bytes=4-7")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("expected 206, got %d (%s)", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != "4567" {
		t.Fatalf("expected range body '4567', got %q", rec.Body.String())
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing nosniff header")
	}

	// Reject non-book locator type
	badTypeToken := signTestBookToken(t, secret, token.Locator{
		Type:         "video",
		RootID:       "books",
		RelativePath: "sample.epub",
	}, true)
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/streamer/books/"+badTypeToken, nil))
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for non-book locator, got %d", rec2.Code)
	}

	// Reject path traversal
	traversalToken := signTestBookToken(t, secret, token.Locator{
		Type:         "book",
		RootID:       "books",
		RelativePath: "../etc/passwd",
	}, true)
	rec3 := httptest.NewRecorder()
	handler.ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, "/streamer/books/"+traversalToken, nil))
	if rec3.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for traversal, got %d", rec3.Code)
	}
}
