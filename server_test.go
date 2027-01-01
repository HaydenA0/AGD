package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testAddr = "127.0.0.1:1234"

func TestServer(t *testing.T) {
	parent := t.TempDir()
	folder := filepath.Join(parent, "project")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(folder, "src"), 0o755))
	must(os.Mkdir(filepath.Join(folder, ".git"), 0o755))
	must(os.WriteFile(filepath.Join(parent, "secret"), []byte("secret"), 0o644))
	must(os.WriteFile(filepath.Join(folder, "a b#.txt"), []byte("hello"), 0o644))
	must(os.WriteFile(filepath.Join(folder, "src", "main.c"), []byte("int main;"), 0o644))
	must(os.WriteFile(filepath.Join(folder, "bin"), []byte("\x7fELF\x00"), 0o644))
	must(os.Symlink("../secret", filepath.Join(folder, "escape")))
	must(os.Symlink("src", filepath.Join(folder, "link")))

	root, err := os.OpenRoot(folder)
	must(err)
	defer root.Close()
	dbg, err := newDebugger(folder, "codelldb")
	must(err)
	handler := newHandler(root, dbg, "project", testAddr)

	tests := []struct {
		name, host, url string
		status          int
		body            string
	}{
		{"index", testAddr, "/", 200, "<title>agd</title>"},
		{"monaco", testAddr, "/monaco/loader.js", 200, ""},
		{"root listing", testAddr, "/api/dir?path=", 200,
			`{"folder":"project","entries":[{"name":"link","dir":true},{"name":"src","dir":true},{"name":"a b#.txt","dir":false},{"name":"bin","dir":false},{"name":"escape","dir":false}]}`},
		{"subfolder", testAddr, "/api/dir?path=src", 200, `"main.c"`},
		{"file", testAddr, "/api/file?path=src/main.c", 200, "int main;"},
		{"odd name", testAddr, "/api/file?path=a%20b%23.txt", 200, "hello"},
		{"binary", testAddr, "/api/file?path=bin", 415, ""},
		{"folder as file", testAddr, "/api/file?path=src", 415, ""},
		{"missing", testAddr, "/api/file?path=nope", 404, ""},
		{"parent path", testAddr, "/api/file?path=../secret", 400, ""},
		{"escaping symlink", testAddr, "/api/file?path=escape", 400, ""},
		{"foreign host", "evil.example", "/api/dir?path=", 403, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", tt.url, nil)
			req.Host = tt.host
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tt.status {
				t.Errorf("status %d, want %d: %.200s", rec.Code, tt.status, rec.Body)
			}
			if !strings.Contains(rec.Body.String(), tt.body) {
				t.Errorf("body %.300q does not contain %q", rec.Body, tt.body)
			}
		})
	}
}

func TestStartRejectsOtherSites(t *testing.T) {
	folder := t.TempDir()
	root, err := os.OpenRoot(folder)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	dbg, err := newDebugger(folder, "codelldb")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/api/debug/start", strings.NewReader(`{"program":"/bin/true"}`))
	req.Host = testAddr
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	newHandler(root, dbg, "project", testAddr).ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Errorf("status %d, want 403", rec.Code)
	}
}
