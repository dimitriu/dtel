# Spring PetClinic

Eight upstream tests exercise HTTP requests, expected crashes, and concurrent
pet registration on H2. [Set up the pinned checkout and Java agent](guide.md#prepare-the-workspace)
or start with the [bundled registration.ndjson trace](../README.md) (34 spans).

## Prerequisites

The commands below need Bash, jq 1.7 or newer, dtel on PATH, and a JDK
and Maven for the captures (the [guide](guide.md#prepare-the-workspace)
pins JDK 25 and Maven 3.10.x). They use two variables; set them from the
repository root:

```bash
example="$PWD/examples/petclinic"
work=$(mktemp -d)
```

`capture.sh` also reads `PETCLINIC` and `AGENT`, which the guide's setup
step exports:

```bash
"$example/setup.sh" "$work/deps"   # pinned checkout and agent, needs network
export PETCLINIC="$work/deps/spring-petclinic"
export AGENT="$work/deps/agent.jar"
```

Skip the setup when `PETCLINIC` and `AGENT` already point at copies you
have. Each section below derives its own run variables (`selected`,
`head_run`, `full`) from the job reports.

## Why did a passing test run produce errors?

```bash
"$example/capture.sh" selected "$work/selected" > "$work/selected.log" 2>&1
selected=$(jq -er .directory "$work/selected/job.json")
"$example/text.sh" "$selected"
```

```text
PetClinic | exit 0 | complete | 0 rejected
Logs 124 | spans 276 | error spans 6 | traces 157
Metrics 1323 points | 26 names

GET /oups
HTTP  SERVER SPANS  HISTOGRAM REQUESTS  LINKED ERROR LOGS
500   2             2                   2

POST /owners/{ownerId}/pets/new (traces with JDBC spans)
HTTP  TRACE SPANS  JDBC SPANS  JDBC ERRORS  FAILED SQL
200   34           13          1            UPDATE pets
302   21           8           0            -

JVM memory at latest export (MiB)
JVM  HEAP        NON-HEAP
1    144         179
```

The two crash tests passed because they expected HTTP 500 from `GET /oups`.

## Which operation logged the crash?

```bash
dashboard="$work/dashboard.json"
"$example/dashboard.sh" "$selected" > "$dashboard"
jq -r '.crash_requests[] as $request | $request.logs[] |
  select(.sev_num >= 17 and .span_id == $request.span_id) |
  "\(.sev)  \(.linked_span)"' "$dashboard"
```

```text
SEVERE  GET /oups
SEVERE  GET /oups
```

Both server spans have a `SEVERE` log joined by the exact trace and span IDs.

## Which SQL operation failed under HTTP 200?

```bash
jq -r '.pet_registration[] | select(.http_status == 200) | .database_errors[] |
  (.path[:-1][] | "\(.kind)  \(.name)  \(.status)"),
  "\(.path[-1].kind)  \(.operation) \(.table)  \(.path[-1].status)"' "$dashboard"
```

```text
CLIENT  POST  UNSET
SERVER  POST /owners/{ownerId}/pets/new  UNSET
INTERNAL  OwnerRepository.saveAndFlush  ERROR
CLIENT  UPDATE pets  ERROR
```

PetClinic handled the failed update by rendering the validation form with HTTP 200.

## How many crashes does a head-sampled trace capture show?

```bash
OTEL_TRACES_SAMPLER=parentbased_traceidratio OTEL_TRACES_SAMPLER_ARG=0.25 \
  "$example/capture.sh" selected "$work/head25" > "$work/head25.log" 2>&1
head_run=$(jq -er .directory "$work/head25/job.json")
"$example/text.sh" "$head_run" |
  awk '/^GET \/oups$/ {show=1} /^$/ {show=0} show'
```

```text
GET /oups
HTTP  SERVER SPANS  HISTOGRAM REQUESTS  LINKED ERROR LOGS
500   1             2                   1
```

Head sampling retained one crash trace in this run, and the HTTP histogram counted both requests.

## What changes in the default Maven suite?

On a runner without a Docker API server, the two MySQL and two PostgreSQL
tests skip. See the [full-suite setup](guide.md#capture-the-selected-and-default-suites)
for Docker runners.

```bash
DOCKER_HOST=unix:///nonexistent "$example/capture.sh" full "$work/full" \
  > "$work/full.log" 2>&1
full=$(jq -er .directory "$work/full/job.json")
"$example/compare.sh" "$selected" "$full" | jq -r '
  .routes[] |
  select(.method == "POST" and (.route == "/owners/new" or
    .route == "/owners/{ownerId}/pets/new")) |
  "\(.method) \(.route)  \(.left_requests) -> \(.right_requests)"'
```

```text
POST /owners/new  0 -> 4
POST /owners/{ownerId}/pets/new  2 -> 8
```

The default suite passed 79 of 83 discovered tests and exercised both POST routes more often.

[PetClinic guide](guide.md) covers setup, live following, tail sampling,
exports, replay, and the CI template. Combine this dashboard with
[smaller shared queries](../recipes.md#build-a-report-from-smaller-queries).
For an ASCII trace waterfall and metric charts of any finished run, run
[../demo/augment.sh](../demo/augment.sh) (see
[../demo/README.md](../demo/README.md)).
