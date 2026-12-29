//go:build ignore

// Check that relative Markdown links and their anchors resolve inside a
// directory tree. scripts/verify.sh runs it against a packaged archive,
// whose file set is a subset of the checkout, so links that only work in
// the repository are caught before a release.
//
// Usage: go run scripts/linkcheck.go DIR
package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

var (
	linkRE   = regexp.MustCompile(`(!?)\[[^\]]*\]\(([^)]*)\)`)
	atxRE    = regexp.MustCompile(`^#{1,6}[ \t]+(.*?)[ \t]*#*[ \t]*$`)
	setextRE = regexp.MustCompile(`^(=+|-+)[ \t]*$`)
	fenceRE  = regexp.MustCompile(`^[ \t]*(` + "```" + `|~~~)`)
)

// slug approximates the GitHub anchor slug: lowercase, drop punctuation,
// keep letters, digits, spaces, hyphens and underscores, spaces become
// hyphens.
func slug(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == ' ' || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	return strings.ReplaceAll(b.String(), " ", "-")
}

// stripFences removes fenced code blocks so that links and headers inside
// examples are not checked.
func stripFences(text string) string {
	var b strings.Builder
	inFence := false
	for _, line := range strings.Split(text, "\n") {
		if fenceRE.MatchString(line) {
			inFence = !inFence
			continue
		}
		if !inFence {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// headers returns the anchor slugs of the ATX and setext headers.
func headers(text string) map[string]bool {
	set := map[string]bool{}
	lines := strings.Split(stripFences(text), "\n")
	for i, line := range lines {
		if m := atxRE.FindStringSubmatch(line); m != nil {
			set[slug(m[1])] = true
			continue
		}
		if i > 0 && setextRE.MatchString(line) &&
			strings.TrimSpace(lines[i-1]) != "" && !setextRE.MatchString(lines[i-1]) {
			set[slug(lines[i-1])] = true
		}
	}
	return set
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: linkcheck DIR")
		os.Exit(2)
	}
	root := os.Args[1]

	var files []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "dist" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(d.Name(), ".md") {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "linkcheck:", err)
		os.Exit(2)
	}

	cache := map[string]map[string]bool{}
	headersOf := func(path string) map[string]bool {
		if set, ok := cache[path]; ok {
			return set
		}
		data, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintln(os.Stderr, "linkcheck:", err)
			os.Exit(2)
		}
		set := headers(string(data))
		cache[path] = set
		return set
	}

	total := 0
	var failures []string
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			fmt.Fprintln(os.Stderr, "linkcheck:", err)
			os.Exit(2)
		}
		text := stripFences(string(data))
		rel, _ := filepath.Rel(root, file)
		for _, m := range linkRE.FindAllStringSubmatchIndex(text, -1) {
			if text[m[2]:m[3]] == "!" {
				continue // image
			}
			target := strings.TrimSpace(text[m[4]:m[5]])
			if i := strings.IndexAny(target, " \t"); i >= 0 {
				target = target[:i] // drop an optional link title
			}
			target = strings.Trim(target, "<>")
			if target == "" || strings.Contains(target, "://") ||
				strings.HasPrefix(target, "mailto:") {
				continue
			}
			total++
			line := 1 + strings.Count(text[:m[0]], "\n")
			filePart, anchor, _ := strings.Cut(target, "#")
			dest := file
			if filePart != "" {
				dest = filepath.Join(filepath.Dir(file), filePart)
			}
			info, err := os.Stat(dest)
			if err != nil {
				failures = append(failures,
					fmt.Sprintf("%s:%d: missing file %s", rel, line, target))
				continue
			}
			if anchor == "" || info.IsDir() || !strings.HasSuffix(dest, ".md") {
				continue
			}
			set := headersOf(dest)
			if !set[slug(anchor)] && !set[anchor] {
				failures = append(failures,
					fmt.Sprintf("%s:%d: missing anchor %s", rel, line, target))
			}
		}
	}

	if len(failures) > 0 {
		for _, f := range failures {
			fmt.Fprintln(os.Stderr, "linkcheck:", f)
		}
		fmt.Fprintf(os.Stderr, "linkcheck: %d broken link(s) across %d markdown files\n",
			len(failures), len(files))
		os.Exit(1)
	}
	fmt.Printf("linkcheck: %d relative links across %d markdown files resolve\n",
		total, len(files))
}
