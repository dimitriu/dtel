# Synthetic metric series generator (prototype)
# Usage: jq -nc --arg project openobserve -f gen-metrics.jq
# Emits dtel metric rows (NDJSON) shaped after the two example projects.
# SIMULATED data, deterministic, for presentation demos only.
# Time base: T0 + n seconds, n = 0..11 (12 export rounds, 1s apart).

def T0: 1797188127000000000;
def ts($n): (T0 + $n * 1000000000) | tostring;
def rounds: [range(0; 12)];
def clamp($lo; $hi): if . < $lo then $lo elif . > $hi then $hi else . end;

def row($n; $service; $name; $kind; $unit; $attr; $extra):
  {v:1, signal:"metric", ts:ts($n), service:$service, res:{}, attr:$attr,
   name:$name, kind:$kind, unit:$unit, start_ts:ts(0)}
   + (if $kind == "gauge" then {} else {temporality:"cumulative"} end)
   + $extra;

if $project == "openobserve" then
  # Application request counter, three phases: healthy, outage, recovery.
  (rounds[] as $n |
    row($n; "dotnet_demo-reporting-service"; "dotnet_demo.requests"; "sum"; "{request}";
        {operation:"BuildReport", outcome:"success"};
        {val:(if $n < 8 then 1 else 2 end | tostring)}),
    row($n; "dotnet_demo-reporting-service"; "dotnet_demo.requests"; "sum"; "{request}";
        {operation:"BuildReport", outcome:"failure"};
        {val:(if $n < 4 then 0 else 1 end | tostring)})),
  # Audit restarts at n=6: the old series stops, a new one starts.
  ([range(0; 6)][] as $n |
    row($n; "dotnet_demo-audit-service"; "dotnet_demo.requests"; "sum"; "{request}";
        {operation:"QueryAudit", outcome:"success"}; {val:"1"})),
  ([range(6; 12)][] as $n |
    row($n; "dotnet_demo-audit-service"; "dotnet_demo.requests"; "sum"; "{request}";
        {operation:"QueryAudit", outcome:"success"};
        {val:"1", start_ts:ts(6)})),
  # Memory gauge: rising series for the sparkline.
  (rounds[] as $n |
    row($n; "dotnet_demo-reporting-service"; "process.memory.usage"; "gauge"; "By";
        {}; {val:(((90 + $n * 4) * 1048576) | tostring)})),
  # HTTP server duration histogram, cumulative, per route+status.
  (rounds[] as $n |
    row($n; "dotnet_demo-reporting-service"; "http.server.request.duration";
        "histogram"; "s"; {route:"/reports/build", status:"200"};
        {histogram:{explicitBounds:[0.05,0.1,0.25,0.5,1.0],
          bucketCounts:[($n | clamp(0;2) | tostring),
                        (($n - 2) | clamp(0;3) | tostring),
                        "2", "1", "0", "0"],
          count:((($n | clamp(0;2)) + (($n - 2) | clamp(0;3)) + 3) | tostring),
          sum:"0.42"}}),
    row($n; "dotnet_demo-reporting-service"; "http.server.request.duration";
        "histogram"; "s"; {route:"/reports/build", status:"500"};
        {histogram:{explicitBounds:[0.05,0.1,0.25,0.5,1.0],
          bucketCounts:["0", (if $n < 4 then "0" else "1" end), "0", "0", "0", "0"],
          count:(if $n < 4 then "0" else "1" end), sum:"0.158"}}))
elif $project == "petclinic" then
  (rounds[] as $n |
    row($n; "petclinic"; "jvm.memory.used"; "gauge"; "By";
        {"jvm.memory.type":"heap"};
        {val:(((120 + ($n % 5) * 6 + ($n / 5 | floor) * 4) * 1048576) | tostring)}),
    row($n; "petclinic"; "jvm.memory.used"; "gauge"; "By";
        {"jvm.memory.type":"non-heap"};
        {val:(((170 + $n) * 1048576) | tostring)})),
  (rounds[] as $n |
    row($n; "petclinic"; "http.server.request.duration"; "histogram"; "s";
        {route:"/oups", status:"500"};
        {histogram:{explicitBounds:[0.05,0.1,0.25,0.5,1.0],
          bucketCounts:["0", (if $n < 2 then "0" else "2" end), "0", "0", "0", "0"],
          count:(if $n < 2 then "0" else "2" end), sum:"0.124"}}),
    row($n; "petclinic"; "http.server.request.duration"; "histogram"; "s";
        {route:"/owners/{ownerId}/pets/new", status:"200"};
        {histogram:{explicitBounds:[0.05,0.1,0.25,0.5,1.0],
          bucketCounts:["0","0","0","0",(if $n < 3 then "0" else "1" end),"0"],
          count:(if $n < 3 then "0" else "1" end), sum:"0.699"}}))
else empty
end
