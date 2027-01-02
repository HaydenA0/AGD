package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// target is a program that cargo can build, or a test in one.
type target struct {
	Package  string   `json:"package"` // cargo's id of the package
	Kind     string   `json:"kind"`    // bin or example. For a test also lib, or test for a file in tests/
	Name     string   `json:"name"`
	Label    string   `json:"label"` // tells it apart from the others
	Group    string   `json:"group"` // the heading it is listed under
	Test     string   `json:"test"`  // the full name of the test, or empty
	Features []string `json:"features"`
}

// building is a build that cargo is working on, or a profile.
type building struct {
	cancel context.CancelFunc
	done   chan struct{}  // closed when the program runs, the build has failed or the profile is there
	stdin  io.WriteCloser // of the program that is being profiled
	typed  string         // what went into stdin
}

func cargo(ctx context.Context, folder string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "cargo", args...)
	cmd.Dir = folder
	cmd.Env = append(os.Environ(), "CARGO_TERM_COLOR=never")
	// Cancelling has to reach the compilers that cargo runs too.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	return cmd
}

// cargoTargets returns the programs of the cargo project that the folder is in,
// starting with the one that is most likely wanted, and then the tests.
func cargoTargets(folder string) ([]target, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := cargo(ctx, folder, "metadata", "--no-deps", "--format-version=1").Output()
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return nil, errors.New(strings.TrimSpace(string(exit.Stderr)))
		}
		return nil, err
	}
	var metadata struct {
		Packages []struct {
			ID, Name     string
			ManifestPath string `json:"manifest_path"`
			DefaultRun   string `json:"default_run"`
			Targets      []struct {
				Kind             []string
				Name             string
				Test             bool
				SrcPath          string   `json:"src_path"`
				RequiredFeatures []string `json:"required-features"`
			}
		}
	}
	if err := json.Unmarshal(out, &metadata); err != nil {
		return nil, err
	}
	type ranked struct {
		target
		rank int
	}
	var found []ranked
	names := map[string]int{}
	for _, p := range metadata.Packages {
		inside, err := filepath.Rel(filepath.Dir(p.ManifestPath), folder)
		here := err == nil && filepath.IsLocal(inside)
		for _, t := range p.Targets {
			if kind := testKind(t.Kind); t.Test && kind != "" {
				group := "Tests in " + t.Name
				switch kind {
				case "bin":
					group += " (program)"
				case "test":
					group = "Tests in tests/" + t.Name
				}
				if len(metadata.Packages) > 1 && t.Name != p.Name {
					group += ", " + p.Name
				}
				rank := 6
				if !here {
					rank++
				}
				for _, name := range rustTests(t.SrcPath) {
					found = append(found, ranked{target{p.ID, kind, t.Name, name, group, name, append([]string{}, t.RequiredFeatures...)}, rank})
				}
			}
			kind := ""
			for _, k := range []string{"bin", "example"} {
				if slices.Contains(t.Kind, k) {
					kind = k
				}
			}
			if kind == "" {
				continue
			}
			label, rank := t.Name, 0
			if kind == "example" {
				label, rank = t.Name+" (example)", 2
			} else if t.Name != p.DefaultRun {
				rank = 1
			}
			if !here {
				rank += 3
			}
			names[label]++
			found = append(found, ranked{target{p.ID, kind, t.Name, label, "Programs", "", append([]string{}, t.RequiredFeatures...)}, rank})
		}
	}
	slices.SortStableFunc(found, func(a, b ranked) int { return a.rank - b.rank })
	targets := []target{}
	for _, f := range found {
		if f.Test == "" && names[f.Label] > 1 {
			for _, p := range metadata.Packages {
				if p.ID == f.Package {
					f.Label = p.Name + ": " + f.Label
				}
			}
		}
		targets = append(targets, f.target)
	}
	return targets, nil
}

// testKind returns which of cargo's options builds the tests of a target.
func testKind(kinds []string) string {
	for _, k := range kinds {
		switch k {
		case "bin", "test":
			return k
		case "lib", "rlib", "dylib", "cdylib", "staticlib", "proc-macro":
			return "lib"
		}
	}
	return ""
}

// cargoBuild builds the target and returns the path of the program, and the
// folder of its package. What cargo prints is passed to print as it arrives.
func cargoBuild(ctx context.Context, folder string, t target, print func(string), options ...string) (program, home string, err error) {
	args := []string{"build"}
	if t.Test != "" {
		args = []string{"test", "--no-run"}
	}
	args = append(args, "--message-format=json-render-diagnostics", "--package="+t.Package)
	args = append(args, options...)
	switch {
	case t.Test != "" && t.Kind == "lib":
		args = append(args, "--lib")
	case t.Kind == "bin" || t.Kind == "example" || t.Test != "" && t.Kind == "test":
		args = append(args, "--"+t.Kind+"="+t.Name)
	default:
		return "", "", fmt.Errorf("can't build a target of the kind %q", t.Kind)
	}
	if len(t.Features) > 0 {
		args = append(args, "--features="+strings.Join(t.Features, ","))
	}
	cmd := cargo(ctx, folder, args...)
	var messages bytes.Buffer
	cmd.Stdout = &messages
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return "", "", err
	}
	if err := cmd.Start(); err != nil {
		return "", "", err
	}
	lines := bufio.NewReader(stderr)
	for {
		line, err := lines.ReadString('\n')
		print(line)
		if err != nil {
			break
		}
	}
	io.Copy(io.Discard, stderr)
	if err := cmd.Wait(); err != nil {
		return "", "", err
	}
	for line := range bytes.Lines(messages.Bytes()) {
		var message struct {
			Reason, Executable string
			ManifestPath       string `json:"manifest_path"`
			Target             struct {
				Name string
				Kind []string
			}
			Profile struct{ Test bool }
		}
		if json.Unmarshal(line, &message) == nil && message.Reason == "compiler-artifact" && message.Executable != "" &&
			message.Profile.Test == (t.Test != "") && message.Target.Name == t.Name &&
			(slices.Contains(message.Target.Kind, t.Kind) || testKind(message.Target.Kind) == t.Kind) {
			return message.Executable, filepath.Dir(message.ManifestPath), nil
		}
	}
	return "", "", errors.New("cargo didn't say where the program is")
}

// beginBuild reserves the debugger, which does one thing at a time.
func (d *debugger) beginBuild(mode, message, language string) (context.Context, *building, error) {
	ctx, cancel := context.WithCancel(context.Background())
	b := &building{cancel: cancel, done: make(chan struct{})}
	d.mu.Lock()
	if d.session != nil || d.build != nil {
		d.mu.Unlock()
		cancel()
		return nil, nil, errBusy
	}
	d.build = b
	d.mu.Unlock()
	d.update(func(st *debugState) {
		*st = debugState{Status: "running", Mode: mode, Message: message, Language: cmp.Or(language, st.Language)}
	})
	return ctx, b, nil
}

func (d *debugger) endBuild(b *building) {
	b.cancel()
	d.mu.Lock()
	d.build = nil
	d.mu.Unlock()
}

// launch returns how to run the target. home is the folder of its package.
func (t target) launch(folder, home string, arguments []string) launchOptions {
	how := launchOptions{language: languageRust, arguments: arguments, folder: folder}
	if t.Test != "" {
		// The same as what "cargo test" does, except for showing the
		// output at once. One thread keeps libtest out of the way.
		how.arguments = []string{t.Test, "--exact", "--nocapture", "--include-ignored", "--test-threads=1"}
		how.folder = home
		how.environment = map[string]string{"CARGO_MANIFEST_DIR": home}
	}
	return how
}

// buildFailure says why cargoBuild failed.
func buildFailure(err error) string {
	if _, failed := errors.AsType[*exec.ExitError](err); failed {
		return "Build failed"
	}
	return "Could not run cargo: " + err.Error()
}

// buildAndStart builds the target and then starts it like start. It returns
// once the build runs; how that goes is part of the state.
func (d *debugger) buildAndStart(t target, breakpoints map[string][]int, arguments ...string) error {
	return d.buildAndStartIn(modeDebug, t, breakpoints, arguments...)
}

func (d *debugger) buildAndStartIn(mode string, t target, breakpoints map[string][]int, arguments ...string) error {
	ctx, b, err := d.beginBuild(mode, "Building "+t.Label, languageRust)
	if err != nil {
		return err
	}
	go func() {
		defer close(b.done)
		code := d.beforeBuild(ctx)
		program, home, err := cargoBuild(ctx, d.folder, t, d.print)
		message := ""
		if err == nil {
			d.remember(code, snapshotRun)
		}
		if err != nil {
			message = buildFailure(err)
		} else if ctx.Err() == nil {
			how := t.launch(d.folder, home, arguments)
			how.mode = mode
			if err = d.startProgram(program, breakpoints, false, how); err != nil {
				message = err.Error()
			}
		}
		if ctx.Err() != nil {
			err, message = ctx.Err(), "Stopped"
		}
		d.endBuild(b)
		if err != nil {
			d.update(func(st *debugState) {
				*st = debugState{Status: "idle", Mode: mode, Message: message, Output: st.Output, Language: st.Language}
			})
		}
	}()
	return nil
}
