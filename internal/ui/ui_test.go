package ui

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// tags: console_ui
func TestEmbeddedDashboardAndAssets(t *testing.T) {
	handler := Handler()
	for _, test := range []struct {
		path        string
		contentType string
		contains    string
	}{
		{path: "/", contentType: "text/html", contains: "Connection Pressure Map"},
		{path: "/assets/app.css", contentType: "text/css", contains: "--hue-1-500"},
		{path: "/assets/app.js", contentType: "application/javascript", contains: "/api/v1/status"},
		{path: "/assets/brand/logo-mark.svg", contentType: "image/svg+xml", contains: "Database Accelerator mark"},
		{path: "/assets/fonts/BricolageGrotesque-Variable.ttf", contentType: "font/ttf"},
	} {
		t.Run(test.path, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, test.path, nil)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d", response.Code)
			}
			if !strings.Contains(response.Header().Get("Content-Type"), test.contentType) {
				t.Fatalf("content type = %q", response.Header().Get("Content-Type"))
			}
			if test.contains != "" && !strings.Contains(response.Body.String(), test.contains) {
				t.Fatalf("body missing %q", test.contains)
			}
		})
	}
}

// tags: console_ui
func TestUnknownDashboardRouteIs404(t *testing.T) {
	response := httptest.NewRecorder()
	Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/missing", nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("status = %d", response.Code)
	}
}

// The console must work on a server without internet access, and the content
// security policy forbids inline code.
// tags: console_ui
func TestConsoleLoadsNothingFromOutside(t *testing.T) {
	index := string(readEmbedded(t, "assets/index.html"))
	for _, name := range []string{"assets/index.html", "assets/app.css", "assets/app.js"} {
		content := string(readEmbedded(t, name))
		for _, forbidden := range []string{"https://", "http://", "innerHTML", "eval("} {
			if strings.Contains(content, forbidden) {
				t.Errorf("%s contains %q", name, forbidden)
			}
		}
	}
	for _, inline := range []string{" style=", " onclick=", "<style"} {
		if strings.Contains(index, inline) {
			t.Errorf("index.html contains %q, which the content security policy blocks", inline)
		}
	}
	for _, name := range regexp.MustCompile(`/assets/([a-zA-Z0-9/._-]+)`).FindAllStringSubmatch(index+string(readEmbedded(t, "assets/app.css")), -1) {
		response := httptest.NewRecorder()
		Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/assets/"+name[1], nil))
		if response.Code != http.StatusOK {
			t.Errorf("%s is used but not served", name[0])
		}
	}
}

// Every id the script looks up must exist, because a missing one stops it.
// tags: console_ui
func TestConsoleScriptFindsItsElements(t *testing.T) {
	index := string(readEmbedded(t, "assets/index.html"))
	script := string(readEmbedded(t, "assets/app.js"))
	for _, match := range regexp.MustCompile(`(?:byId|drawFacts|countFacts|drawChips)\("([a-z-]+)"`).FindAllStringSubmatch(script, -1) {
		if !strings.Contains(index, `id="`+match[1]+`"`) {
			t.Errorf("no element has the id %q", match[1])
		}
	}
	for _, match := range regexp.MustCompile(` (?:for|aria-labelledby|aria-describedby|aria-controls)="([a-z -]+)"`).FindAllStringSubmatch(index, -1) {
		for _, id := range strings.Fields(match[1]) {
			if !strings.Contains(index, `id="`+id+`"`) {
				t.Errorf("a label points to the missing id %q", id)
			}
		}
	}
}

// tags: console_ui
func TestConsoleRespectsUserPreferences(t *testing.T) {
	css := string(readEmbedded(t, "assets/app.css"))
	for _, required := range []string{"prefers-reduced-motion", "prefers-color-scheme: dark", "forced-colors", ":focus-visible"} {
		if !strings.Contains(css, required) {
			t.Errorf("app.css does not handle %s", required)
		}
	}
}

// tags: console_ui
func TestDashboardRejectsUnlistedAssets(t *testing.T) {
	for _, target := range []string{"/assets/fonts/OFL.txt", "/assets/fonts/missing.ttf"} {
		response := httptest.NewRecorder()
		Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, target, nil))
		if response.Code != http.StatusNotFound {
			t.Fatalf("%s status = %d", target, response.Code)
		}
	}
}

// tags: console_ui
func readEmbedded(t *testing.T, name string) []byte {
	t.Helper()
	data, err := fs.ReadFile(embedded, name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
