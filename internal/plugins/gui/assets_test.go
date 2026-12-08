package gui

import (
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"

	"ouroboros/internal/home"
)

func TestAssetAndWebpageFileFailures(t *testing.T) {
	oldFront := frontendFiles
	oldPage := webpageFiles
	t.Cleanup(func() {
		frontendFiles = oldFront
		webpageFiles = oldPage
	})

	frontendFiles = func() (fs.FS, error) { return nil, errors.New("no frontend") }
	if got := readAssetVersion(); got != "" {
		t.Fatalf("readAssetVersion with broken frontend = %q, want empty", got)
	}
	front := newWebFront(home.Dir(t.TempDir()), fakeProfile("pythia"))
	rec := httptest.NewRecorder()
	front.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/app.js", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("GET /app.js with broken frontend = %d, want 500", rec.Code)
	}

	// Missing app.css hits the ReadFile failure branch in readAssetVersion.
	frontendFiles = func() (fs.FS, error) {
		return fstest.MapFS{"app.js": &fstest.MapFile{Data: []byte("console.log(1)")}}, nil
	}
	if got := readAssetVersion(); got != "" {
		t.Fatalf("readAssetVersion without app.css = %q, want empty", got)
	}

	// Broken webpageFiles in page().
	webpageFiles = func() (fs.FS, error) { return nil, errors.New("no webpage") }
	rec = httptest.NewRecorder()
	front.page(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("page() with broken webpageFiles = %d, want 500", rec.Code)
	}

	// Missing index.html in webpageFiles.
	webpageFiles = func() (fs.FS, error) { return fstest.MapFS{}, nil }
	rec = httptest.NewRecorder()
	front.page(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("page() without index.html = %d, want 500", rec.Code)
	}
}
