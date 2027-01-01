//go:build ignore

// Command notices generates the embedded legal texts from actual linked
// packages. It uses only the Go standard library.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

var releaseTargets = []string{
	"linux/amd64",
	"linux/arm64",
	"darwin/amd64",
	"darwin/arm64",
	"freebsd/amd64",
	"openbsd/amd64",
	"netbsd/amd64",
}

var legalNames = []string{
	"LICENSE",
	"LICENSE.txt",
	"LICENSE.md",
	"NOTICE",
	"NOTICE.txt",
	"PATENTS",
}

type module struct {
	Path    string
	Version string
	Dir     string
	Main    bool
}

type packageInfo struct {
	ImportPath string
	Dir        string
	Standard   bool
	ForTest    bool
	Module     *module
	Error      *struct {
		Err string
	}
}

type noticeKey struct {
	label string
	name  string
}

type notice struct {
	data   []byte
	target string
}

type generator struct {
	notices map[noticeKey]notice
	mains   map[string]module
}

func main() {
	log.SetFlags(0)
	output := flag.String("o", "", "output file (required)")
	flag.Parse()
	if *output == "" || flag.NArg() != 0 {
		log.Fatal("usage: notices -o OUTPUT")
	}
	data, err := generate()
	if err != nil {
		log.Fatal(err)
	}
	if err := writeAtomic(*output, data); err != nil {
		log.Fatal(err)
	}
}

func generate() ([]byte, error) {
	g := &generator{
		notices: make(map[noticeKey]notice),
		mains:   make(map[string]module),
	}
	for _, target := range releaseTargets {
		packages, err := listPackages(target)
		if err != nil {
			return nil, err
		}
		modules := make(map[string]bool)
		linked := 0
		for _, p := range packages {
			if p.Error != nil {
				return nil, fmt.Errorf("%s: package %s: %s", target, p.ImportPath, p.Error.Err)
			}
			if p.Standard || p.ForTest {
				continue
			}
			linked++
			if p.Module == nil {
				return nil, fmt.Errorf("%s: linked package %s has no module information", target, p.ImportPath)
			}
			m := *p.Module
			label, err := moduleLabel(m)
			if err != nil {
				return nil, fmt.Errorf("%s: package %s: %w", target, p.ImportPath, err)
			}
			modules[label] = true
			if m.Main {
				if m.Path != "github.com/dimitriu/dtel" {
					return nil, fmt.Errorf("%s: unexpected main module %s", target, m.Path)
				}
				if previous, ok := g.mains[label]; ok && previous.Dir != m.Dir {
					return nil, fmt.Errorf("%s: conflicting main module directories for %s", target, label)
				}
				g.mains[label] = m
			}
			if err := g.addLegalAt(label, m.Dir, m.Dir, target); err != nil {
				return nil, err
			}
			if err := g.addPackageLegal(label, m, p.Dir, target); err != nil {
				return nil, fmt.Errorf("%s: package %s: %w", target, p.ImportPath, err)
			}
		}
		fmt.Fprintf(os.Stderr, "notices: %s: %d linked non-test packages, %d modules\n", target, linked, len(modules))
	}
	if len(g.mains) != 1 {
		return nil, fmt.Errorf("expected one main module, found %d", len(g.mains))
	}
	mainLabels := make([]string, 0, len(g.mains))
	for label := range g.mains {
		mainLabels = append(mainLabels, label)
	}
	sort.Strings(mainLabels)
	for _, label := range mainLabels {
		m := g.mains[label]
		if err := g.addRequired(label, "LICENSE", filepath.Join(m.Dir, "LICENSE"), "main module"); err != nil {
			return nil, err
		}
		if err := g.addRequired(label, "internal/dtelsql/LICENSE", filepath.Join(m.Dir, "internal", "dtelsql", "LICENSE"), "main module"); err != nil {
			return nil, err
		}
	}
	goroot, err := goRoot()
	if err != nil {
		return nil, err
	}
	const toolchain = "go toolchain (GOROOT)"
	for _, name := range []string{"LICENSE", "PATENTS"} {
		if err := g.addRequired(toolchain, name, filepath.Join(goroot, name), "GOROOT"); err != nil {
			return nil, err
		}
	}
	return g.render()
}

func moduleLabel(m module) (string, error) {
	if m.Path == "" || m.Dir == "" {
		return "", errors.New("incomplete module information")
	}
	if m.Main {
		return m.Path + " (main module)", nil
	}
	if m.Version == "" {
		return "", fmt.Errorf("module %s has no version", m.Path)
	}
	return m.Path + "@" + m.Version, nil
}

func listPackages(target string) ([]packageInfo, error) {
	goos, goarch, ok := strings.Cut(target, "/")
	if !ok || goos == "" || goarch == "" {
		return nil, fmt.Errorf("invalid target %q", target)
	}
	cmd := exec.Command("go", "list", "-mod=readonly", "-deps", "-json", ".")
	cmd.Env = environment(map[string]string{
		"GOOS":         goos,
		"GOARCH":       goarch,
		"CGO_ENABLED":  "0",
		"GOENV":        "off",
		"GOWORK":       "off",
		"GOFLAGS":      "",
		"GOMAXPROCS":   "2",
		"GOEXPERIMENT": "",
		"GOAMD64":      "v1",
		"GOARM64":      "v8.0",
	})
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		message := strings.TrimSpace(stderr.String())
		if message != "" {
			return nil, fmt.Errorf("go list for %s: %w: %s", target, err, message)
		}
		return nil, fmt.Errorf("go list for %s: %w", target, err)
	}
	var packages []packageInfo
	decoder := json.NewDecoder(&stdout)
	for {
		var p packageInfo
		if err := decoder.Decode(&p); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("decode go list for %s: %w", target, err)
		}
		packages = append(packages, p)
	}
	return packages, nil
}

func goRoot() (string, error) {
	cmd := exec.Command("go", "env", "GOROOT")
	cmd.Env = environment(map[string]string{
		"GOENV":   "off",
		"GOWORK":  "off",
		"GOFLAGS": "",
	})
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("go env GOROOT: %w", err)
	}
	root := strings.TrimSpace(string(output))
	if root == "" {
		return "", errors.New("go env GOROOT returned an empty path")
	}
	return root, nil
}

func environment(overrides map[string]string) []string {
	env := os.Environ()
	result := make([]string, 0, len(env)+len(overrides))
	for _, entry := range env {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, replace := overrides[key]; !replace {
			result = append(result, entry)
		}
	}
	keys := make([]string, 0, len(overrides))
	for key := range overrides {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		result = append(result, key+"="+overrides[key])
	}
	return result
}

func (g *generator) addPackageLegal(label string, m module, dir, target string) error {
	rel, err := filepath.Rel(m.Dir, dir)
	if err != nil {
		return err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("package directory is outside module %s", label)
	}
	for current := filepath.Clean(dir); ; current = filepath.Dir(current) {
		if err := g.addLegalAt(label, m.Dir, current, target); err != nil {
			return err
		}
		if current == filepath.Clean(m.Dir) {
			return nil
		}
		parent := filepath.Dir(current)
		if parent == current {
			return fmt.Errorf("package directory is outside module %s", label)
		}
	}
}

func (g *generator) addLegalAt(label, moduleDir, dir, target string) error {
	for _, name := range legalNames {
		path := filepath.Join(dir, name)
		rel, err := filepath.Rel(moduleDir, path)
		if err != nil {
			return err
		}
		if err := g.addOptional(label, filepath.ToSlash(rel), path, target); err != nil {
			return err
		}
	}
	return nil
}

func (g *generator) addOptional(label, name, path, target string) error {
	_, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat legal file %s :: %s: %w", label, name, err)
	}
	return g.addRequired(label, name, path, target)
}

func (g *generator) addRequired(label, name, path, target string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read legal file %s :: %s: %w", label, name, err)
	}
	for offset, b := range data {
		if b < 0x80 {
			continue
		}
		line := 1 + bytes.Count(data[:offset], []byte{'\n'})
		column := offset + 1
		if newline := bytes.LastIndexByte(data[:offset], '\n'); newline >= 0 {
			column = offset - newline
		}
		return fmt.Errorf("non-ASCII legal text in %s :: %s at byte offset %d (line %d, column %d); lead review required", label, name, offset, line, column)
	}
	key := noticeKey{label: label, name: name}
	if previous, ok := g.notices[key]; ok {
		if !bytes.Equal(previous.data, data) {
			return fmt.Errorf("conflicting duplicate legal content for %s :: %s between %s and %s", label, name, previous.target, target)
		}
		return nil
	}
	g.notices[key] = notice{data: bytes.Clone(data), target: target}
	return nil
}

func (g *generator) render() ([]byte, error) {
	keys := make([]noticeKey, 0, len(g.notices))
	for key := range g.notices {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].label == keys[j].label {
			return keys[i].name < keys[j].name
		}
		return keys[i].label < keys[j].label
	})
	var out bytes.Buffer
	out.WriteString("dtel embedded license and notice texts\n")
	out.WriteString("Generated from actual non-test linked packages for these targets:\n")
	for _, target := range releaseTargets {
		fmt.Fprintf(&out, "  %s\n", target)
	}
	out.WriteString("Selection command: go list -mod=readonly -deps -json . with CGO_ENABLED=0.\n")
	out.WriteString("Section labels use logical module names and relative filenames.\n\n")
	for _, key := range keys {
		data := g.notices[key].data
		fmt.Fprintf(&out, "----- BEGIN %s :: %s (%d bytes) -----\n", key.label, key.name, len(data))
		out.Write(data)
		fmt.Fprintf(&out, "\n----- END %s :: %s -----\n\n", key.label, key.name)
	}
	return out.Bytes(), nil
}

func writeAtomic(path string, data []byte) (err error) {
	file, err := os.CreateTemp(filepath.Dir(path), ".notices-")
	if err != nil {
		return err
	}
	temporary := file.Name()
	defer func() {
		_ = file.Close()
		if err != nil {
			_ = os.Remove(temporary)
		}
	}()
	if err = file.Chmod(0o644); err != nil {
		return err
	}
	written, err := file.Write(data)
	if err != nil {
		return err
	}
	if written != len(data) {
		return io.ErrShortWrite
	}
	if err = file.Close(); err != nil {
		return err
	}
	if err = os.Rename(temporary, path); err != nil {
		return err
	}
	return nil
}
