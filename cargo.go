package main

import (
	"bufio"
	"bytes"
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

// target is a program that cargo can build.
type target struct {
	Package  string   `json:"package"` // cargo's id of the package
	Kind     string   `json:"kind"`    // bin or example
	Name     string   `json:"name"`
	Label    string   `json:"label"` // tells it apart from the others
	Features []string `json:"features"`
}

// building is a build that cargo is working on.
type building struct {
	cancel context.CancelFunc
	done   chan struct{} // closed when the program runs or the build has failed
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
// starting with the one that is most likely wanted.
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
			found = append(found, ranked{target{p.ID, kind, t.Name, label, append([]string{}, t.RequiredFeatures...)}, rank})
		}
	}
	slices.SortStableFunc(found, func(a, b ranked) int { return a.rank - b.rank })
	targets := []target{}
	for _, f := range found {
		if names[f.Label] > 1 {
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

// cargoBuild builds the target and returns the path of the program. What cargo
// prints is passed to print as it arrives.
func cargoBuild(ctx context.Context, folder string, t target, print func(string)) (string, error) {
	if t.Kind != "bin" && t.Kind != "example" {
		return "", fmt.Errorf("can't build a target of the kind %q", t.Kind)
	}
	args := []string{"build", "--message-format=json-render-diagnostics", "--package=" + t.Package, "--" + t.Kind + "=" + t.Name}
	if len(t.Features) > 0 {
		args = append(args, "--features="+strings.Join(t.Features, ","))
	}
	cmd := cargo(ctx, folder, args...)
	var messages bytes.Buffer
	cmd.Stdout = &messages
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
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
		return "", err
	}
	for line := range bytes.Lines(messages.Bytes()) {
		var message struct {
			Reason, Executable string
			Target             struct {
				Name string
				Kind []string
			}
		}
		if json.Unmarshal(line, &message) == nil && message.Reason == "compiler-artifact" && message.Executable != "" &&
			message.Target.Name == t.Name && slices.Contains(message.Target.Kind, t.Kind) {
			return message.Executable, nil
		}
	}
	return "", errors.New("cargo didn't say where the program is")
}

// buildAndStart builds the target and then starts it like start. It returns
// once the build runs; how that goes is part of the state.
func (d *debugger) buildAndStart(t target, breakpoints map[string][]int, arguments ...string) error {
	ctx, cancel := context.WithCancel(context.Background())
	b := &building{cancel: cancel, done: make(chan struct{})}
	d.mu.Lock()
	if d.session != nil || d.build != nil {
		d.mu.Unlock()
		cancel()
		return errBusy
	}
	d.build = b
	d.mu.Unlock()
	d.update(func(st *debugState) {
		*st = debugState{Status: "running", Message: "Building " + t.Name, Language: languageRust}
	})
	go func() {
		defer close(b.done)
		defer cancel()
		program, err := cargoBuild(ctx, d.folder, t, d.print)
		message := "Build failed"
		if err == nil && ctx.Err() == nil {
			how := launchOptions{language: languageRust, arguments: arguments, folder: d.folder}
			err = d.startProgram(program, breakpoints, false, how)
			if err != nil {
				message = err.Error()
			}
		} else if _, failed := errors.AsType[*exec.ExitError](err); err != nil && !failed {
			message = "Could not run cargo: " + err.Error()
		}
		if ctx.Err() != nil {
			err, message = ctx.Err(), "Stopped"
		}
		d.mu.Lock()
		d.build = nil
		d.mu.Unlock()
		if err != nil {
			d.update(func(st *debugState) {
				*st = debugState{Status: "idle", Message: message, Output: st.Output, Language: st.Language}
			})
		}
	}()
	return nil
}
