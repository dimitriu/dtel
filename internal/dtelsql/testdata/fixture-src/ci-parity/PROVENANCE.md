# CI parity fixture sources (card 37, second-review wave D, review ISSUE 18b)

The ORIGINAL ndjson excerpts the two sealed CI parity fixtures were
imported from, committed here so the independent jq oracles and the
negative controls run from THIS repository alone - no sibling
/home/vlad/src/dtel checkout is needed for the parity job.

## Files and digests

| File | Bytes | SHA-256 |
| --- | --- | --- |
| petclinic/registration.ndjson | 12543 | 506e7277ff4472aca4ba96957ab1a640d38a86041970d740fb3de2f3b9f423f7 |
| openobserve/outage.ndjson | 7967 | 5ee9b2ad21ad119a0603779adcc90f611f18b1dc5989eb64889a35e9d2c2e4b8 |

Both digests were recomputed from the actual bytes on 2026-12-29 and
match the values listed in review-codex-2.txt (ISSUE 18b) exactly; the
two files total 20,510 bytes as the review states. TestPort33FixtureProvenance
re-verifies the digests on every run (a missing or changed committed
input FAILS the test - it never skips).

## Upstream source (attribution)

- Upstream repository: dtel, read-only reference checkout
  /home/vlad/src/dtel, revision 54a26a46041f4facb2d60be0fc3eea1cf5111a82
  (branch jq-lib, "Merge prep/v0.1.5-pins", 2026-12-29).
- Source paths:
  - examples/petclinic/registration.ndjson (PetClinic registration
    excerpt; 0 logs / 34 spans / 0 metrics)
  - examples/openobserve/outage.ndjson (OpenObserve outage excerpt;
    9 logs / 14 spans / 3 metrics)
- These are excerpts of the dtel example workloads (spring-petclinic
  and the OpenObserve dotnet_demo), captured by the dtel example
  capture scripts; see the upstream examples/ directories for the
  workload definitions.

## Writer binary version (recorded SEPARATELY from the source checkout)

The sealed fixtures were produced by the dtel WRITER binary:

    dtel v0.1.5-0.20261229002302-b69121d5e1be

This is the binary's own version string (`dtel --version`), recorded
separately from the source checkout revision above: the binary that
wrote the fixtures and the checkout the excerpts were copied from are
two different provenance facts.

## Import commands (how the sealed fixtures were produced)

    dtel --store /tmp/<store> write -f testdata/fixture-src/ci-parity/petclinic/registration.ndjson
    dtel --store /tmp/<store> write -f testdata/fixture-src/ci-parity/openobserve/outage.ndjson

Each write creates one sealed run directory under the store; the run
directories were copied to testdata/sealed-petclinic-registration and
testdata/sealed-openobserve-outage. The imported rows are byte-identical
to these originals per signal (re-verified by TestPort33FixtureProvenance
with zstd -dc on every gate). The original write reports (exit_code
null) are preserved unmodified in the fixtures.

## Optional upstream refresh (kept separate)

Comparing these committed copies against a NEWER upstream checkout is
an explicit, optional step - never part of the parity job. Set
DTEL_SQL_UPSTREAM_ROOT to the upstream checkout root (and DTEL_BIN to
the writer binary to use) to run it:

    DTEL_SQL_UPSTREAM_ROOT=/home/vlad/src/dtel go test -count=1 -run 'Port33|Port37' .

Without the variable the refresh subtest does not run at all (the
plain gate command shows zero skips by name); the parity comparisons
themselves always run from the committed copies above.

## Additional consumers (2026-12-30, review 3 wave 6 dedup)

attr_card30_test.go's TestAttrOpenObserveMetrics and
TestAttrPetClinic read these same committed excerpts (ISSUE 20
follow-up, review 3 disposition 6). Wave 6 (f50dbc6) first copied
them under testdata/fixture-src/attr-card30/; the lead removed that
duplicate directory after verifying identical SHA-256 digests, so
this file remains the single provenance record for both consumers.
