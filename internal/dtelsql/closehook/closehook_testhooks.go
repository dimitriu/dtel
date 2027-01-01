//go:build testhooks

// Build-tag-gated activation of the closehook test hook (card 36
// follow-up, doc/07 D153): this file is compiled ONLY into binaries
// built with -tags testhooks. It installs the failing-closer hook from the
// DTEL_SQL_TEST_FAIL_CLOSE environment variable so subprocess tests
// can make every scanner close fail inside a CHILD process (in-process
// assignment cannot reach a child). Default builds - go build ./...,
// the released dtel-sql/dtelcat/poc binaries and any consumer of the
// driver - do not compile this file: they contain no env-var lookup
// and setting the variable has no effect on them (pinned by
// cmd/dtel-sql TestFix36SubprocessDefaultBuildIgnoresEnvVar).
//
// Test binaries that need this activation must be built with
//
//	go build -tags testhooks -o <bin> ./cmd/dtel-sql
//
// (see cmd/dtel-sql/fix_card36_test.go cliBinaryTesthooks).
package closehook

import (
	"fmt"
	"os"
)

func init() {
	if v := os.Getenv("DTEL_SQL_TEST_FAIL_CLOSE"); v != "" {
		OnClose = func(name string) error {
			return fmt.Errorf("injected close failure (DTEL_SQL_TEST_FAIL_CLOSE=%s) on %s", v, name)
		}
	}
}
