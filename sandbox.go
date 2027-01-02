package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// sandbox is a copy of a cargo project to build and run changed code in. Each
// folder is at the path that it really has, but below another one, so that
// relative paths between the projects still work. It stays in the cache, so
// that the next time only what has changed is compiled.
type sandbox struct {
	project string // the user's folder
	folder  string // its copy
	files   string // takes the place of /
	builds  string // cargo's target directory
	kept    string // for the programs
	lock    *os.File
}

const mostCopied = 1 << 30 // bytes

func newSandbox(project string) (*sandbox, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return nil, err
	}
	name, err := projectFile(project)
	if err != nil {
		return nil, err
	}
	home := filepath.Join(cache, "agd", strings.TrimSuffix(filepath.Base(name), ".json"))
	files := filepath.Join(home, "files")
	s := &sandbox{project: project, folder: filepath.Join(files, project), files: files, builds: filepath.Join(home, "target"), kept: filepath.Join(home, "programs")}
	for _, folder := range []string{files, s.kept} {
		if err := os.MkdirAll(folder, 0o700); err != nil {
			return nil, err
		}
	}
	if s.lock, err = os.OpenFile(filepath.Join(home, "lock"), os.O_CREATE|os.O_RDWR, 0o600); err != nil {
		return nil, err
	}
	// The kernel unlocks it when agd ends, in whatever way.
	if err := syscall.Flock(int(s.lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		s.lock.Close()
		return nil, errors.New("another agd is trying versions of this project")
	}
	return s, nil
}

func (s *sandbox) close() {
	os.RemoveAll(s.kept)
	s.lock.Close()
}

// projectFolders returns the folders that cargo needs for the one in folder:
// the workspace, and packages elsewhere that it uses by their path.
func projectFolders(ctx context.Context, folder string) (folders []string, skip string, err error) {
	asked := map[string]bool{}
	var ask func(folder string, first bool) error
	ask = func(folder string, first bool) error {
		if asked[folder] {
			return nil
		}
		asked[folder] = true
		out, err := cargo(ctx, folder, "metadata", "--no-deps", "--format-version=1").Output()
		if err != nil {
			if exit, ok := errors.AsType[*exec.ExitError](err); ok {
				return errors.New(strings.TrimSpace(string(exit.Stderr)))
			}
			return err
		}
		var metadata struct {
			Root     string `json:"workspace_root"`
			Target   string `json:"target_directory"`
			Packages []struct {
				ManifestPath string `json:"manifest_path"`
				Dependencies []struct{ Path string }
			}
		}
		if err := json.Unmarshal(out, &metadata); err != nil {
			return err
		}
		if first {
			skip = metadata.Target
		}
		add := func(folder string) {
			if !slices.ContainsFunc(folders, func(f string) bool { return isInside(f, folder) }) {
				folders = append(folders, folder)
			}
		}
		add(metadata.Root)
		for _, p := range metadata.Packages {
			add(filepath.Dir(p.ManifestPath))
			for _, needed := range p.Dependencies {
				if needed.Path != "" && !isInside(metadata.Root, needed.Path) {
					if err := ask(needed.Path, false); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	err = ask(folder, true)
	return folders, skip, err
}

func isInside(folder, path string) bool {
	inside, err := filepath.Rel(folder, path)
	return err == nil && filepath.IsLocal(inside)
}

// sync makes the copy the same as the project. Files that are the same already
// keep their time, because cargo looks at it to see what to compile again, and
// changed ones get a new time, even if the user's file is older.
func (s *sandbox) sync(ctx context.Context) error {
	folders, skip, err := projectFolders(ctx, s.project)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(folders, func(f string) bool { return isInside(f, s.project) }) {
		return errors.New("the folder is not part of the cargo project")
	}
	wanted := map[string]bool{s.files: true}
	want := func(path string) {
		for ; !wanted[path]; path = filepath.Dir(path) {
			wanted[path] = true
		}
	}
	// The settings in the folders around it apply too. Those of the user are
	// found without a copy.
	home, _ := os.UserHomeDir()
	for folder := filepath.Dir(s.project); ; folder = filepath.Dir(folder) {
		for _, name := range []string{".cargo/config.toml", ".cargo/config", "rust-toolchain.toml", "rust-toolchain"} {
			path := filepath.Join(folder, name)
			data, err := os.ReadFile(path)
			if err != nil || folder == home && strings.HasPrefix(name, ".cargo/") {
				continue
			}
			to := filepath.Join(s.files, path)
			want(to)
			if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
				return err
			}
			if err := writeIfChanged(to, data, 0o600); err != nil {
				return err
			}
		}
		if folder == filepath.Dir(folder) {
			break
		}
	}
	copied := int64(0)
	for _, folder := range folders {
		want(filepath.Join(s.files, folder))
		if err := os.MkdirAll(filepath.Join(s.files, folder), 0o700); err != nil {
			return err
		}
		err := filepath.WalkDir(folder, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			to := filepath.Join(s.files, path)
			switch {
			case entry.IsDir():
				if path != folder && isSkipped(path, skip) {
					return fs.SkipDir
				}
				want(to)
				if info, err := os.Lstat(to); err == nil && !info.IsDir() {
					os.Remove(to)
				}
				return os.MkdirAll(to, 0o700)
			case entry.Type() == fs.ModeSymlink:
				target, err := os.Readlink(path)
				if err != nil {
					return err
				}
				if real := target; !filepath.IsAbs(real) && !isInside(folder, filepath.Join(filepath.Dir(path), real)) {
					target = filepath.Join(filepath.Dir(path), real)
				}
				want(to)
				if now, err := os.Readlink(to); err == nil && now == target {
					return nil
				}
				os.RemoveAll(to)
				return os.Symlink(target, to)
			case !entry.Type().IsRegular():
				return nil // sockets and such
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if copied += info.Size(); copied > mostCopied {
				return fmt.Errorf("the project has more than %d MB of files, which is too much to copy", mostCopied>>20)
			}
			want(to)
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			return writeIfChanged(to, data, info.Mode().Perm()|0o600)
		})
		if err != nil {
			return err
		}
	}
	// What was deleted, or left behind by programs that ran here.
	return filepath.WalkDir(s.files, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || wanted[path] {
			return err
		}
		if err := os.RemoveAll(path); err != nil {
			return err
		}
		if entry.IsDir() {
			return fs.SkipDir
		}
		return nil
	})
}

// isSkipped reports whether a folder has nothing that belongs to a project.
func isSkipped(path, targets string) bool {
	return path == targets || slices.Contains([]string{".git", "node_modules"}, filepath.Base(path)) || isCache(path)
}

// isCache reports whether a folder has the mark that cargo and others put into
// those that can be made again.
func isCache(folder string) bool {
	_, err := os.Stat(filepath.Join(folder, "CACHEDIR.TAG"))
	return err == nil
}

func writeIfChanged(path string, data []byte, mode fs.FileMode) error {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode().IsRegular() && info.Size() == int64(len(data)) {
			if now, err := os.ReadFile(path); err == nil && bytes.Equal(now, data) {
				return os.Chmod(path, mode)
			}
		}
		// It can be a link, or read-only.
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		return err
	}
	return os.Chmod(path, mode)
}

// write changes the copy of one of the user's files.
func (s *sandbox) write(path string, data []byte) error {
	real, err := filepath.EvalSymlinks(path) // the copy may only have a link to it
	if err != nil {
		return err
	}
	to := filepath.Join(s.files, real)
	if _, err := os.Lstat(to); err != nil {
		return errors.New("the file is not part of the cargo project")
	}
	return writeIfChanged(to, data, 0o600)
}

// apply changes the code in the copy to that of the snapshot.
func (s *sandbox) apply(code *snapshot, stored func(hash string) ([]byte, error)) error {
	// A link in the copy can lead to the user's files. The root refuses these.
	root, err := os.OpenRoot(s.files)
	if err != nil {
		return err
	}
	defer root.Close()
	inside := func(path string) string { return strings.TrimPrefix(path, "/") }
	for _, folder := range code.Folders {
		err := filepath.WalkDir(filepath.Join(s.files, folder), func(path string, entry fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil || !entry.Type().IsRegular() || !isCode(path) || entry.Name() == "Cargo.lock" {
				return err
			}
			name := strings.TrimPrefix(path, s.files)
			if _, ok := code.Files[name]; ok {
				return nil
			}
			return root.Remove(inside(name))
		})
		if err != nil {
			return err
		}
	}
	for path, hash := range code.Files {
		data, err := stored(hash)
		if err != nil {
			return err
		}
		name := inside(path)
		if info, err := root.Lstat(name); err == nil {
			if now, err := root.ReadFile(name); err == nil && info.Mode().IsRegular() && bytes.Equal(now, data) {
				continue // with its old time
			}
			if err := root.RemoveAll(name); err != nil {
				return err
			}
		} else if err := root.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			return err
		}
		if err := root.WriteFile(name, data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// keep puts a program aside, as the next build replaces it.
func (s *sandbox) keep(program string, i int) (string, error) {
	to := filepath.Join(s.kept, fmt.Sprintf("%d", i+1), filepath.Base(program))
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return "", err
	}
	data, err := os.ReadFile(program)
	if err != nil {
		return "", err
	}
	return to, writeIfChanged(to, data, 0o700)
}

// target returns the same target in the copy, where its package has another id.
func (s *sandbox) target(t target) (target, error) {
	targets, err := cargoTargets(s.folder)
	if err != nil {
		return target{}, err
	}
	for _, c := range targets {
		if c.Kind == t.Kind && c.Name == t.Name && c.Test == t.Test && c.Label == t.Label && c.Group == t.Group {
			return c, nil
		}
	}
	return target{}, fmt.Errorf("%s is not in the project any more", t.Label)
}
