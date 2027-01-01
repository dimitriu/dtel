// Package closehook is the test-only failing-closer injection point
// for the dtelsql signal scanner (card 36, second-review wave C,
// finding R7; build-tag follow-up per the wave C lead gate, doc/07
// D153). A real close failure on a regular file cannot be forced
// deterministically, so tests inject one here instead of relying on
// filesystem behavior:
//
//   - in-process tests (the driver package and the cmd/dtel-sql
//     adapter tests) set OnClose directly and restore it afterwards.
//     OnClose is a plain exported variable: it can only be set by
//     code running INSIDE the process, so a default build contains no
//     reachable hook - no environment variable, no file, no network
//     input can install one;
//   - subprocess tests (a built dtel-sql binary, where exit codes
//     must be asserted as a real process) need the hook installed
//     inside the CHILD process, which in-process assignment cannot
//     reach. That activation lives in closehook_testhooks.go behind
//     the //go:build testhooks tag: only a binary built with
//     -tags testhooks reads the DTEL_SQL_TEST_FAIL_CLOSE environment
//     variable. A default build (go build ./..., the released
//     binaries, any consumer of the driver) contains no env-var
//     lookup at all - setting the variable on a default-built binary
//     has NO effect (pinned by
//     cmd/dtel-sql TestFix36SubprocessDefaultBuildIgnoresEnvVar).
//
// dtelsql consults OnClose once per scanner close (scan.go
// SignalScanner.Close), after the real close ran; it is nil unless
// in-process code set it. The hook exists so the R7 close-error
// propagation can be exercised end to end, including the CLI's
// exit-2 mapping, without changing any production behavior.
package closehook

// OnClose, when non-nil, is called by every SignalScanner.Close with
// the scanner's data file name after the real close ran. A non-nil
// result becomes the close error when the real close succeeded (a
// real close error always wins). Tests discriminate by file name to
// fail only one side of a join. It is settable only by in-process
// code; the environment-variable activation that installs it in a
// child process is build-tag gated (closehook_testhooks.go,
// //go:build testhooks) and absent from default builds.
var OnClose func(name string) error
