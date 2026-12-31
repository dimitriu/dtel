package dtelsql

// Review 5 R3 root units: derived fields are rendered with a literal
// tab join, never with an escaping TSV formatter. The validator covers
// every C0 codepoint, DEL and every C1 codepoint, while ordinary
// backslashes survive byte-for-byte. End-to-end baseline/incident and
// diagnostic-cell controls live in cmd/dtel-sql/review5_r3_test.go.

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func review5R3Render(t *testing.T, value any) (string, string, int) {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal jq input: %v", err)
	}
	return portRunJQStdin(t, "", "-n", "-r", "-L", portOracleDirAbs(t),
		"--argjson", "v", string(encoded), `include "ci-helpers"; $v | render_tab_row`)
}

func TestReview5R3RenderTabRowPreservesBackslashes(t *testing.T) {
	fields := []string{"healthy", `trace\x`, `span\\x`, `correlation\x`}
	stdout, stderr, code := review5R3Render(t, fields)
	if code != 0 {
		t.Fatalf("render_tab_row valid backslashes: exit %d, stderr %q", code, stderr)
	}
	want := strings.Join(fields, "\t") + "\n"
	if stdout != want {
		t.Errorf("rendered bytes = %q, want exact literal-tab/backslash bytes %q", stdout, want)
	}
}

func TestReview5R3RenderRejectsEveryControlCodepoint(t *testing.T) {
	// C0 is 0..31, DEL is 127, and C1 is 128..159. Test the complete
	// ranges deliberately rather than relying on a tab/newline regex.
	codepoints := make([]int, 0, 32+1+32)
	for cp := 0; cp <= 31; cp++ {
		codepoints = append(codepoints, cp)
	}
	codepoints = append(codepoints, 127)
	for cp := 128; cp <= 159; cp++ {
		codepoints = append(codepoints, cp)
	}
	for _, cp := range codepoints {
		t.Run(fmt.Sprintf("U+%04X", cp), func(t *testing.T) {
			value := []string{"safe", "BAD" + string(rune(cp)) + "SENTINEL"}
			stdout, stderr, code := review5R3Render(t, value)
			if code != 5 {
				t.Errorf("control U+%04X: exit %d, want jq validation exit 5; stdout %q stderr %q", cp, code, stdout, stderr)
			}
			if stdout != "" {
				t.Errorf("control U+%04X was rendered before rejection: %q", cp, stdout)
			}
			if strings.Contains(stdout+stderr, "SENTINEL") || strings.Contains(stdout+stderr, "BAD") {
				t.Errorf("control U+%04X echoed its raw value; stdout %q stderr %q", cp, stdout, stderr)
			}
		})
	}
}

func TestReview5R3NoTSVRenderingInDerivedPaths(t *testing.T) {
	for _, path := range []string{
		"testdata/ci-parity/check.sh",
		"testdata/ci-parity/oracle/ci-helpers.jq",
	} {
		data := mustReadFile(t, path)
		if strings.Contains(string(data), "@tsv") {
			t.Errorf("%s still contains @tsv in a derived-field path", path)
		}
		if !strings.Contains(string(data), `join("\t")`) {
			t.Errorf("%s does not contain the literal tab join", path)
		}
	}
}
