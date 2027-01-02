package main

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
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

// newHandler serves the frontend, read-only access to the files in root, and
// the debugger. os.Root refuses paths and symlinks that lead outside it.
func newHandler(root *os.Root, dbg *debugger, folder, addr string) http.Handler {
	web, err := fs.Sub(webFiles, "web")
	if err != nil {
		panic(err)
	}
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, value any, err error) {
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(value)
	}
	mux.HandleFunc("POST /api/definition", func(w http.ResponseWriter, r *http.Request) {
		var at codePosition
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&at); err != nil {
			fail(w, err)
			return
		}
		found, err := dbg.navigator.definition(r.Context(), at)
		reply(w, found, err)
	})
	// Files outside of the folder, only if they had a definition.
	mux.HandleFunc("GET /api/outside", func(w http.ResponseWriter, r *http.Request) {
		file := r.URL.Query().Get("path")
		if !dbg.navigator.isOutside(file) {
			fail(w, fs.ErrPermission)
			return
		}
		folder, err := os.OpenRoot(filepath.Dir(file))
		if err != nil {
			fail(w, err)
			return
		}
		defer folder.Close()
		data, err := readFile(folder, filepath.Base(file))
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write(data)
	})
	mux.HandleFunc("GET /api/hotspots", func(w http.ResponseWriter, r *http.Request) {
		reply(w, dbg.hotspots(root, selectionOf(r.URL.Query())), nil)
	})
	mux.HandleFunc("GET /api/threads", func(w http.ResponseWriter, r *http.Request) {
		reply(w, dbg.threadPicture(), nil)
	})
	mux.HandleFunc("GET /api/threads/line", func(w http.ResponseWriter, r *http.Request) {
		ms, err := strconv.ParseFloat(r.URL.Query().Get("ms"), 64)
		if err != nil {
			fail(w, err)
			return
		}
		place, err := dbg.lineAt(root, selectionOf(r.URL.Query()), time.Duration(ms*1e6))
		reply(w, place, err)
	})
	mux.HandleFunc("GET /api/history", func(w http.ResponseWriter, r *http.Request) {
		benchmarks, err := savedBenchmarks(dbg.folder)
		reply(w, benchmarks, err)
	})
	mux.HandleFunc("GET /api/history/compare", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		comparison, err := compareRuns(dbg.folder, q.Get("benchmark"), q.Get("before"), q.Get("after"))
		reply(w, comparison, err)
	})
	mux.HandleFunc("GET /api/versions", func(w http.ResponseWriter, r *http.Request) {
		view, err := dbg.viewVersions(r.Context())
		reply(w, view, err)
	})
	mux.HandleFunc("GET /api/versions/diff", func(w http.ResponseWriter, r *http.Request) {
		before, after, err := dbg.diffVersions(r.Context(), r.URL.Query().Get("version"), r.URL.Query().Get("path"))
		reply(w, map[string]string{"before": before, "after": after}, err)
	})
	mux.HandleFunc("POST /api/versions/open", func(w http.ResponseWriter, r *http.Request) {
		if err := dbg.openProject(r.Context()); err != nil {
			fail(w, err)
		}
	})
	mux.HandleFunc("POST /api/versions/add", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Version string `json:"version"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
		if err == nil {
			err = dbg.addVersion(r.Context(), body.Version)
		}
		if err != nil {
			fail(w, err)
		}
	})
	mux.HandleFunc("PUT /api/versions", func(w http.ResponseWriter, r *http.Request) {
		var body versions
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
		if err == nil {
			err = dbg.editVersions(body)
		}
		if err != nil {
			fail(w, err)
		}
	})
	mux.HandleFunc("POST /api/versions/try", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			versions
			Target    *target `json:"target"`
			Arguments string  `json:"arguments"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
		var arguments []string
		if err == nil {
			arguments, err = splitArguments(body.Arguments)
		}
		if err == nil {
			err = dbg.tryVersions(root, body.versions, body.Target, arguments)
		}
		if err != nil {
			fail(w, err)
		}
	})
	mux.HandleFunc("POST /api/versions/use", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Version int `json:"version"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
		if err == nil {
			err = dbg.useVersion(root, body.Version)
		}
		if err != nil {
			fail(w, err)
		}
	})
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
		// Taken before reading, so that a later change can't be missed.
		version := fileVersion(root, queryPath(r))
		w.Header().Set("Cache-Control", "no-store")
		if version != "" && r.Header.Get("If-None-Match") == version {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		data, err := readFile(root, queryPath(r))
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("ETag", version)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write(data)
	})

	mux.HandleFunc("POST /api/debug/start", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Program     string           `json:"program"`
			Breakpoints map[string][]int `json:"breakpoints"`
			TrackMemory bool             `json:"trackMemory"`
			Arguments   string           `json:"arguments"`
			Target      *target          `json:"target"` // to build and run instead of Program
			Mode        string           `json:"mode"`   // debug or tcp
		}
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
		var arguments []string
		if err == nil {
			arguments, err = splitArguments(body.Arguments)
		}
		if err == nil {
			if body.Target != nil {
				mode := modeDebug
				if body.Mode == modeTCP {
					mode = modeTCP
				}
				err = dbg.buildAndStartIn(mode, *body.Target, body.Breakpoints, arguments...)
			} else {
				err = dbg.start(body.Program, body.Breakpoints, body.TrackMemory, arguments...)
			}
		}
		if err != nil {
			fail(w, err)
		}
	})
	mux.HandleFunc("POST /api/profile", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Program   string  `json:"program"`
			Arguments string  `json:"arguments"`
			Target    *target `json:"target"`
			Benchmark string  `json:"benchmark"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
		if err == nil {
			var arguments []string
			if arguments, err = splitArguments(body.Arguments); err == nil {
				err = dbg.startProfile(body.Program, body.Target, arguments, strings.TrimSpace(body.Benchmark))
			}
		}
		if err != nil {
			fail(w, err)
		}
	})
	mux.HandleFunc("POST /api/profile/repeat", func(w http.ResponseWriter, r *http.Request) {
		if err := dbg.repeatProfile(); err != nil {
			fail(w, err)
		}
	})
	mux.HandleFunc("GET /api/benchmark", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(dbg.benchmark())
	})
	mux.HandleFunc("PUT /api/benchmark", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name     *string `json:"name"`
			Baseline *string `json:"baseline"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
		if err == nil {
			err = dbg.changeBenchmark(root, body.Name, body.Baseline)
		}
		if err != nil {
			fail(w, err)
			return
		}
		dbg.update(func(*debugState) {})
	})
	mux.HandleFunc("GET /api/profile", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(dbg.profileOf(root, queryPath(r), selectionOf(r.URL.Query())))
	})
	mux.HandleFunc("POST /api/debug/resume", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Action string `json:"action"`
			Path   string `json:"path"`
			Line   int    `json:"line"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
		if err == nil {
			err = dbg.resume(body.Action, body.Path, body.Line)
		}
		if err != nil {
			fail(w, err)
		}
	})
	mux.HandleFunc("POST /api/debug/call", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Depth int `json:"depth"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
		if err == nil {
			err = dbg.selectCall(body.Depth)
		}
		if err != nil {
			fail(w, err)
		}
	})
	mux.HandleFunc("POST /api/debug/input", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Line string `json:"line"`
			End  bool   `json:"end"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
		if err == nil {
			err = dbg.input(body.Line, body.End)
		}
		if err != nil {
			fail(w, err)
		}
	})
	mux.HandleFunc("POST /api/debug/stop", func(w http.ResponseWriter, r *http.Request) {
		dbg.stop()
	})
	mux.HandleFunc("GET /api/debug/variables", func(w http.ResponseWriter, r *http.Request) {
		ref, err := strconv.Atoi(r.URL.Query().Get("ref"))
		if err != nil {
			fail(w, err)
			return
		}
		variables, err := dbg.variables(ref)
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(variables)
	})
	// POST, because evaluating an expression can change the program.
	mux.HandleFunc("POST /api/debug/elements", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Expr  string `json:"expr"`
			Count int    `json:"count"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
		if err != nil {
			fail(w, err)
			return
		}
		elements, err := dbg.elements(body.Expr, body.Count)
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(elements)
	})
	mux.HandleFunc("GET /api/debug/lookup", func(w http.ResponseWriter, r *http.Request) {
		v, err := dbg.lookup(r.URL.Query().Get("path"))
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	})
	mux.HandleFunc("POST /api/debug/graph", func(w http.ResponseWriter, r *http.Request) {
		var options graphOptions
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&options)
		if err != nil {
			fail(w, err)
			return
		}
		graph, err := dbg.graph(options)
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(graph)
	})
	mux.HandleFunc("GET /api/requests", func(w http.ResponseWriter, r *http.Request) {
		reply(w, dbg.listRequests(), nil)
	})
	mux.HandleFunc("GET /api/requests/{id}", func(w http.ResponseWriter, r *http.Request) {
		for _, one := range dbg.sentRequests() {
			if strconv.Itoa(one.ID) == r.PathValue("id") {
				reply(w, one, nil)
				return
			}
		}
		http.NotFound(w, r)
	})
	mux.HandleFunc("POST /api/requests/{action}", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Address string `json:"address"`
			ID      int    `json:"id"`
			Had     int    `json:"had"`
			Data    []byte `json:"data"` // in base64
			On      bool   `json:"on"`   // for hold; or the end of the input follows
		}
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2*mostRequest)).Decode(&body)
		if err == nil {
			switch r.PathValue("action") {
			case "send":
				err = dbg.send(body.Address, body.Data, body.On)
			case "release":
				err = dbg.releaseRequest(body.ID, body.Had, body.Data)
			case "hold":
				dbg.setHold(body.On)
			case "end":
				err = dbg.endInput(body.ID)
			case "close":
				err = dbg.closeRequest(body.ID)
			default:
				err = errors.New("unknown action")
			}
		}
		if err != nil {
			fail(w, err)
		}
	})
	mux.HandleFunc("GET /api/command", func(w http.ResponseWriter, r *http.Request) {
		reply(w, dbg.lastCommand(), nil)
	})
	mux.HandleFunc("POST /api/command/{action}", func(w http.ResponseWriter, r *http.Request) {
		if !fromOwnUser(r) {
			http.Error(w, "only the user who runs agd can run commands", http.StatusForbidden)
			return
		}
		var body struct {
			Text string `json:"text"`
			End  bool   `json:"end"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
		if err == nil {
			switch r.PathValue("action") {
			case "run":
				err = dbg.runCommand(body.Text)
			case "type":
				err = dbg.typeToCommand(body.Text, body.End)
			case "stop":
				err = dbg.stopCommand()
			default:
				err = errors.New("unknown action")
			}
		}
		if err != nil {
			fail(w, err)
		}
	})
	mux.HandleFunc("GET /api/network", func(w http.ResponseWriter, r *http.Request) {
		var t target
		err := json.Unmarshal([]byte(r.URL.Query().Get("target")), &t)
		var n network
		if err == nil {
			n, err = dbg.network(r.Context(), t)
		}
		reply(w, n, err)
	})
	mux.HandleFunc("GET /api/targets", func(w http.ResponseWriter, r *http.Request) {
		targets, err := cargoTargets(dbg.folder)
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(targets)
	})
	type remembered struct {
		Breakpoints map[string][]int `json:"breakpoints"`
		Choices     json.RawMessage  `json:"choices,omitempty"`
	}
	mux.HandleFunc("GET /api/project", func(w http.ResponseWriter, r *http.Request) {
		breakpoints, choices, err := dbg.loadProject(root)
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(remembered{breakpoints, choices})
	})
	mux.HandleFunc("PUT /api/project", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			remembered
			Shown map[string]map[int]string `json:"shown"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
		if err == nil {
			err = dbg.saveProject(root, body.Breakpoints, body.Shown, body.Choices)
		}
		if err != nil {
			fail(w, err)
		}
	})
	mux.HandleFunc("GET /api/debug/owners", func(w http.ResponseWriter, r *http.Request) {
		owners, err := dbg.owners()
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(owners)
	})
	mux.HandleFunc("GET /api/debug/map", func(w http.ResponseWriter, r *http.Request) {
		memoryMap, err := dbg.memoryMap()
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(memoryMap)
	})
	mux.HandleFunc("GET /api/debug/memory", func(w http.ResponseWriter, r *http.Request) {
		address, err := strconv.ParseUint(r.URL.Query().Get("address"), 10, 64)
		if err != nil {
			fail(w, err)
			return
		}
		count, err := strconv.Atoi(r.URL.Query().Get("count"))
		if err != nil {
			fail(w, err)
			return
		}
		data, err := dbg.readMemory(address, count)
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Write(data)
	})
	mux.HandleFunc("GET /api/debug/events", func(w http.ResponseWriter, r *http.Request) {
		streamState(w, r, dbg)
	})

	// Checking Host stops a website from reading files through DNS rebinding,
	// and the cross-origin check stops one from starting programs.
	protected := http.NewCrossOriginProtection().Handler(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != addr {
			http.Error(w, "unexpected Host header", http.StatusForbidden)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-cache")
		protected.ServeHTTP(w, r)
	})
}

// streamState sends the debug state as server-sent events: once on connecting,
// then after every change.
func streamState(w http.ResponseWriter, r *http.Request, dbg *debugger) {
	changed, cancel := dbg.watch()
	defer cancel()
	w.Header().Set("Content-Type", "text/event-stream")
	for {
		data, err := json.Marshal(dbg.snapshot())
		if err != nil {
			return
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return
		}
		http.NewResponseController(w).Flush()
		// Limits the update rate for programs that print a lot.
		time.Sleep(30 * time.Millisecond)
		select {
		case <-changed:
		case <-r.Context().Done():
			return
		}
	}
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
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, errNoDefinition):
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

// fileVersion changes whenever the file does, also if an editor replaces it.
func fileVersion(root *os.Root, name string) string {
	info, err := root.Stat(name)
	if err != nil {
		return ""
	}
	inode := uint64(0)
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		inode = stat.Ino
	}
	return fmt.Sprintf(`"%x-%x-%x"`, info.ModTime().UnixNano(), info.Size(), inode)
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
