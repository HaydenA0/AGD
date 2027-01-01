package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/textproto"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Definitions come from a language server: rust-analyzer or clangd. These
// need a lot of memory, so one only starts when it is first asked, and ends
// after some time without questions.

const (
	languageServerIdle = 10 * time.Minute
	definitionTimeout  = 90 * time.Second // the first answer needs the whole project
)

var errNoDefinition = errors.New("no definition found")

// navigator finds definitions for the files in a folder.
type navigator struct {
	folder string

	mu      sync.Mutex
	servers map[string]*languageServer // by language
	outside map[string]bool            // files outside of the folder with definitions, which may be shown
}

// codePosition is a place in a file. Lines and columns start at 1.
type codePosition struct {
	Path    string `json:"path"` // relative to the folder, or absolute if Outside is set
	Outside bool   `json:"outside,omitempty"`
	Line    int    `json:"line"`
	Column  int    `json:"column"`
}

type openDocument struct {
	version int
	tag     string
}

type languageServer struct {
	name    string
	command *exec.Cmd
	stdin   io.WriteCloser
	closed  chan struct{} // when it has ended
	ready   chan struct{} // when it knows the project
	idle    *time.Timer

	asking sync.Mutex // one question at a time; also for open
	open   map[string]openDocument

	mu      sync.Mutex
	seq     int
	pending map[int]chan lspMessage
}

type lspMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func newNavigator(folder string) *navigator {
	return &navigator{folder: folder, servers: map[string]*languageServer{}, outside: map[string]bool{}}
}

// languageOf returns the language server's name for the language of a file.
func languageOf(path string) string {
	switch filepath.Ext(path) {
	case ".rs":
		return "rust"
	case ".c", ".h":
		return "c"
	case ".cc", ".cpp", ".cxx", ".hpp", ".hh":
		return "cpp"
	}
	return ""
}

// isOutside reports whether the file was the answer to a question before.
func (n *navigator) isOutside(path string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.outside[path]
}

// definition returns where the name at a position is defined.
func (n *navigator) definition(ctx context.Context, at codePosition) (codePosition, error) {
	none := codePosition{}
	path := at.Path
	if at.Outside {
		if !n.isOutside(path) {
			return none, fs.ErrPermission
		}
	} else {
		if !filepath.IsLocal(path) {
			return none, fs.ErrPermission
		}
		path = filepath.Join(n.folder, path)
	}
	language := languageOf(path)
	if language == "" {
		return none, errors.New("this only works in Rust, C and C++ files")
	}
	ctx, cancel := context.WithTimeout(ctx, definitionTimeout)
	defer cancel()
	s, err := n.server(ctx, language)
	if err != nil {
		return none, err
	}
	s.asking.Lock()
	defer s.asking.Unlock()
	s.idle.Reset(languageServerIdle)
	if err := s.sync(path); err != nil {
		return none, err
	}
	var found []struct {
		URI   string `json:"uri"`
		Range struct {
			Start struct{ Line, Character int } `json:"start"`
		} `json:"range"`
	}
	position := map[string]int{"line": at.Line - 1, "character": at.Column - 1}
	err = s.ask(ctx, "textDocument/definition", map[string]any{"textDocument": map[string]string{"uri": fileURI(path)}, "position": position}, &found)
	if err != nil {
		return none, err
	}
	if len(found) == 0 {
		return none, errNoDefinition
	}
	where, err := url.Parse(found[0].URI)
	if err != nil || where.Scheme != "file" {
		return none, errNoDefinition
	}
	result := codePosition{Path: where.Path, Line: found[0].Range.Start.Line + 1, Column: found[0].Range.Start.Character + 1}
	if relative, err := filepath.Rel(n.folder, where.Path); err == nil && filepath.IsLocal(relative) {
		result.Path = relative
		return result, nil
	}
	result.Outside = true
	n.mu.Lock()
	n.outside[result.Path] = true
	n.mu.Unlock()
	return result, nil
}

func fileURI(path string) string { return (&url.URL{Scheme: "file", Path: path}).String() }

// server returns the running language server, or starts one. Nothing else
// waits while it starts, because others don't need it then.
func (n *navigator) server(ctx context.Context, language string) (*languageServer, error) {
	if language == "cpp" {
		language = "c"
	}
	n.mu.Lock()
	s := n.servers[language]
	if s != nil {
		select {
		case <-s.closed: // it crashed, or was idle
			s = nil
		default:
		}
	}
	if s == nil {
		var err error
		if s, err = startLanguageServer(language, n.folder); err != nil {
			n.mu.Unlock()
			return nil, err
		}
		n.servers[language] = s
	}
	n.mu.Unlock()
	select {
	case <-s.ready:
		return s, nil
	case <-s.closed:
		return nil, fmt.Errorf("%s ended unexpectedly", s.name)
	case <-ctx.Done():
		return nil, fmt.Errorf("%s is still reading the project", s.name)
	}
}

func (n *navigator) stop() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, s := range n.servers {
		s.stop()
	}
}

func startLanguageServer(language, folder string) (*languageServer, error) {
	arguments := []string{"rust-analyzer"}
	if language == "c" {
		// Its index would be written into the folder.
		arguments = []string{"clangd", "--background-index=false", "--log=error"}
	}
	s := &languageServer{name: arguments[0], closed: make(chan struct{}), ready: make(chan struct{}), open: map[string]openDocument{}, pending: map[int]chan lspMessage{}}
	if _, err := exec.LookPath(s.name); err != nil {
		return nil, fmt.Errorf("install %s to go to definitions", s.name)
	}
	s.command = exec.Command(s.name, arguments[1:]...)
	s.command.Dir = folder
	s.command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // Ctrl+C is for agd
	s.command.WaitDelay = time.Second
	stdout, err := s.command.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if s.stdin, err = s.command.StdinPipe(); err != nil {
		return nil, err
	}
	if err := s.command.Start(); err != nil {
		return nil, err
	}
	s.idle = time.AfterFunc(languageServerIdle, s.stop)
	go func() {
		s.read(stdout)
		s.stop()
		s.command.Wait()
		close(s.closed)
	}()
	go func() {
		if err := s.initialize(language, folder); err != nil {
			s.stop()
		}
	}()
	return s, nil
}

// stop ends the server. It also ends by itself when agd does, because that
// closes its input too.
func (s *languageServer) stop() {
	s.idle.Stop()
	s.stdin.Close()
	time.AfterFunc(2*time.Second, func() {
		select {
		case <-s.closed:
		default:
			syscall.Kill(-s.command.Process.Pid, syscall.SIGKILL)
		}
	})
}

func (s *languageServer) initialize(language, folder string) error {
	ctx, cancel := context.WithTimeout(context.Background(), definitionTimeout)
	defer cancel()
	err := s.ask(ctx, "initialize", map[string]any{
		"processId":        os.Getpid(),
		"rootUri":          fileURI(folder),
		"workspaceFolders": []map[string]string{{"uri": fileURI(folder), "name": filepath.Base(folder)}},
		"capabilities":     map[string]any{"experimental": map[string]bool{"serverStatusNotification": true}},
		// It must only read the code: no builds, which would get in the way
		// of the user's own.
		"initializationOptions": map[string]any{
			"checkOnSave":  false,
			"cachePriming": map[string]bool{"enable": false},
			"cargo":        map[string]any{"buildScripts": map[string]bool{"enable": false}},
			"procMacro":    map[string]bool{"enable": false},
			"files":        map[string]string{"watcher": "server"},
		},
	}, nil)
	if err != nil {
		return err
	}
	if err := s.send("initialized", nil, map[string]any{}); err != nil {
		return err
	}
	if language == "rust" {
		return nil // it says when it is ready
	}
	// clangd only knows functions of other files if these are open.
	s.asking.Lock()
	defer s.asking.Unlock()
	const most = 100
	var files []string
	filepath.WalkDir(folder, func(path string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil || len(files) == most:
			return filepath.SkipAll
		case entry.IsDir() && path != folder && (strings.HasPrefix(entry.Name(), ".") || slices.Contains([]string{"target", "node_modules", "build"}, entry.Name())):
			return filepath.SkipDir
		case entry.Type().IsRegular() && slices.Contains([]string{".c", ".cc", ".cpp", ".cxx"}, filepath.Ext(path)):
			files = append(files, path)
		}
		return nil
	})
	for _, path := range files {
		s.sync(path)
	}
	for _, path := range files { // the answer comes when it has read the file
		if err := s.ask(ctx, "textDocument/documentSymbol", map[string]any{"textDocument": map[string]string{"uri": fileURI(path)}}, nil); errors.Is(err, context.DeadlineExceeded) {
			break
		}
	}
	close(s.ready)
	return nil
}

func (s *languageServer) read(stdout io.Reader) {
	reader := textproto.NewReader(bufio.NewReader(stdout))
	for {
		header, err := reader.ReadMIMEHeader()
		if err != nil {
			return
		}
		length, err := strconv.Atoi(header.Get("Content-Length"))
		if err != nil || length < 0 {
			return
		}
		data := make([]byte, length)
		if _, err := io.ReadFull(reader.R, data); err != nil {
			return
		}
		var message lspMessage
		if err := json.Unmarshal(data, &message); err != nil {
			return
		}
		switch {
		case message.Method != "" && message.ID != nil: // a question for the editor
			s.write(map[string]any{"jsonrpc": "2.0", "id": message.ID, "result": nil})
		case message.Method == "experimental/serverStatus":
			var status struct{ Quiescent bool }
			if json.Unmarshal(message.Params, &status) == nil && status.Quiescent {
				select {
				case <-s.ready:
				default:
					close(s.ready)
				}
			}
		case message.Method == "":
			id, _ := strconv.Atoi(string(message.ID))
			s.mu.Lock()
			reply := s.pending[id]
			delete(s.pending, id)
			s.mu.Unlock()
			if reply != nil {
				reply <- message
			}
		}
	}
}

func (s *languageServer) write(message any) error {
	data, err := json.Marshal(message)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = fmt.Fprintf(s.stdin, "Content-Length: %d\r\n\r\n%s", len(data), data)
	return err
}

func (s *languageServer) send(method string, id *int, params any) error {
	message := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	if id != nil {
		message["id"] = *id
	}
	return s.write(message)
}

func (s *languageServer) ask(ctx context.Context, method string, params, result any) error {
	for {
		s.mu.Lock()
		s.seq++
		id := s.seq
		reply := make(chan lspMessage, 1)
		s.pending[id] = reply
		s.mu.Unlock()
		if err := s.send(method, &id, params); err != nil {
			return fmt.Errorf("%s ended unexpectedly", s.name)
		}
		select {
		case message := <-reply:
			const contentModified, serverCancelled = -32801, -32802
			if e := message.Error; e != nil && (e.Code == contentModified || e.Code == serverCancelled) {
				select { // it was busy with a change
				case <-time.After(100 * time.Millisecond):
					continue
				case <-ctx.Done():
					return ctx.Err()
				}
			} else if e != nil {
				return errors.New(s.name + ": " + e.Message)
			}
			if result == nil || len(message.Result) == 0 {
				return nil
			}
			return json.Unmarshal(message.Result, result)
		case <-s.closed:
			return fmt.Errorf("%s ended unexpectedly", s.name)
		case <-ctx.Done():
			s.mu.Lock()
			delete(s.pending, id)
			s.mu.Unlock()
			return ctx.Err()
		}
	}
}

// sync opens the file, and sends the text of all open files that were changed.
// The caller holds asking.
func (s *languageServer) sync(path string) error {
	if _, ok := s.open[path]; !ok {
		s.open[path] = openDocument{}
	}
	for file, document := range s.open {
		root, err := os.OpenRoot(filepath.Dir(file))
		if err != nil {
			continue
		}
		tag := fileVersion(root, filepath.Base(file))
		var text []byte
		if tag != document.tag {
			text, err = readFile(root, filepath.Base(file))
		}
		root.Close()
		if err != nil || tag == "" {
			if file == path {
				delete(s.open, path)
				return cmpError(err, fs.ErrNotExist)
			}
			continue
		}
		if tag == document.tag {
			continue
		}
		first := document.version == 0
		document = openDocument{document.version + 1, tag}
		s.open[file] = document
		if first {
			err = s.send("textDocument/didOpen", nil, map[string]any{"textDocument": map[string]any{
				"uri": fileURI(file), "languageId": languageOf(file), "version": document.version, "text": string(text),
			}})
		} else {
			err = s.send("textDocument/didChange", nil, map[string]any{
				"textDocument":   map[string]any{"uri": fileURI(file), "version": document.version},
				"contentChanges": []map[string]string{{"text": string(text)}},
			})
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func cmpError(err, otherwise error) error {
	if err != nil {
		return err
	}
	return otherwise
}
