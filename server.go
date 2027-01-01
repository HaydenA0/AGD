package main

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"sort"
	"strings"
)

//go:embed all:web
var webFiles embed.FS

const maxFileSize = 20 << 20

type entry struct {
	Name string `json:"name"`
	Dir  bool   `json:"dir"`
}

type listing struct {
	Folder  string  `json:"folder"`
	Entries []entry `json:"entries"`
}

// newHandler serves the frontend and read-only access to the files in root.
// os.Root refuses paths and symlinks that lead outside it.
func newHandler(root *os.Root, folder, addr string) http.Handler {
	web, err := fs.Sub(webFiles, "web")
	if err != nil {
		panic(err)
	}
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(web))
	mux.HandleFunc("GET /api/dir", func(w http.ResponseWriter, r *http.Request) {
		entries, err := listDir(root, queryPath(r))
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(listing{folder, entries})
	})
	mux.HandleFunc("GET /api/file", func(w http.ResponseWriter, r *http.Request) {
		data, err := readFile(root, queryPath(r))
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write(data)
	})

	// Checking Host stops a website from reading files through DNS rebinding.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != addr {
			http.Error(w, "unexpected Host header", http.StatusForbidden)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-cache")
		mux.ServeHTTP(w, r)
	})
}

func queryPath(r *http.Request) string {
	return path.Clean("./" + r.URL.Query().Get("path"))
}

var (
	errNotText = errors.New("not a text file")
	errTooBig  = errors.New("file is larger than 20 MB")
)

func fail(w http.ResponseWriter, err error) {
	status := http.StatusBadRequest
	switch {
	case errors.Is(err, fs.ErrNotExist):
		status = http.StatusNotFound
	case errors.Is(err, fs.ErrPermission):
		status = http.StatusForbidden
	case errors.Is(err, errNotText):
		status = http.StatusUnsupportedMediaType
	case errors.Is(err, errTooBig):
		status = http.StatusRequestEntityTooLarge
	}
	http.Error(w, err.Error(), status)
}

// listDir returns folders first, then files, each sorted by name.
func listDir(root *os.Root, name string) ([]entry, error) {
	dir, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	items, err := dir.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	entries := []entry{}
	for _, item := range items {
		if item.Name() == ".git" {
			continue
		}
		isDir := item.IsDir()
		if item.Type()&fs.ModeSymlink != 0 {
			if info, err := root.Stat(path.Join(name, item.Name())); err == nil {
				isDir = info.IsDir()
			}
		}
		entries = append(entries, entry{item.Name(), isDir})
	}
	sort.Slice(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		if a.Dir != b.Dir {
			return a.Dir
		}
		if la, lb := strings.ToLower(a.Name), strings.ToLower(b.Name); la != lb {
			return la < lb
		}
		return a.Name < b.Name
	})
	return entries, nil
}

func readFile(root *os.Root, name string) ([]byte, error) {
	// Stat before opening: opening a named pipe would block.
	info, err := root.Stat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errNotText
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxFileSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxFileSize {
		return nil, errTooBig
	}
	if bytes.IndexByte(data[:min(len(data), 8192)], 0) >= 0 {
		return nil, errNotText
	}
	return data, nil
}
