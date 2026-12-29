# Metrics renderer
# Input: slurped array of dtel metric rows.
# Output: one ASCII section per metric name:
#   - cumulative sums -> latest-value bars + delta over the run
#   - gauges          -> sparkline + latest value (unit-scaled)
#   - histograms      -> bucket distribution of the latest point
#
# Intuition encoded here: cumulative exports repeat earlier
# observations, so we show the LATEST point and the delta since the
# first, never the sum of all exported points.

def sparkline:
  (min) as $lo | (max) as $hi |
  if length == 0 then ""
  elif $hi == $lo then "▄" * length
  else map(((. - $lo) / ($hi - $lo) * 7) | floor |
           ["▁","▂","▃","▄","▅","▆","▇","█"][.]) | join("")
  end;

def fmt($v; $unit):
  if $unit == "By" then ($v / 1048576 * 10 | round / 10 | tostring) + " MiB"
  elif $unit == "s" then ($v * 1000 | round | tostring) + " ms"
  elif $unit == "ms" then ($v | round | tostring) + " ms"
  elif $unit == "" or $unit == null then ($v | tostring)
  else ($v | tostring) + " " + $unit
  end;

def bar($v; $peak; $width):
  if $peak <= 0 or $v <= 0 then ""
  else ("█" * ([$v / $peak * $width | round, 1] | max))
       | if length > $width then .[0:$width] else . end
  end;

def dims:
  (.attr // {}) | to_entries | map("\(.key)=\(.value)") | join(" ");

def serieskey:
  [.service, .name, .kind, (.unit // ""), (.attr // {} | tostring), (.start_ts // "")]
  | join("|");

# seconds since $t0, with one decimal below 10s
def fmtoff($t0):
  (. - $t0) / 1000000000 |
  if . < 10 then (. * 10 | round / 10 | tostring) else (floor | tostring) end;

# map serieskey -> restart marker, for series that share service and
# dimensions but have a later start_ts (a process restart)
def restart_marks($series; $t0):
  ($series
   | group_by(.[0] | [.service, (.attr // {} | tostring)] | join("|"))
   | map(select(length > 1)
         | (map(.[0].start_ts) | min) as $earliest
         | .[] | select(.[0].start_ts != $earliest) | .[0] as $s
         | {key: ($s | serieskey),
            value: "  [restarted +\($s.start_ts | tonumber | fmtoff($t0))s]"})
   | from_entries);

# --- cumulative sum: latest value per series, delta since first point ---
def render_sum($group; $width):
  ($group | group_by(serieskey) | map(sort_by(.ts | tonumber))) as $series |
  ($series | map(.[-1].val | tonumber) | max) as $lmax |
  ($group | map(.ts | tonumber) | min) as $t0 |
  (restart_marks($series; $t0)) as $marks |
  $series | .[] |
  .[0] as $f | .[-1] as $l |
  ($f.val | tonumber) as $first |
  ($l.val | tonumber) as $latest |
  ($marks[$f | serieskey] // "") as $mark |
  "  \($l.service)  \($l | dims)\($mark)",
  ("    latest │" + bar($latest; $lmax; $width) + " " + fmt($latest; $l.unit))
  + (if $latest != $first
     then "   (+" + fmt($latest - $first; $l.unit) + " since first export)"
     else "" end);

# --- gauge: sparkline of the series + latest value ---
def render_gauge($group; $width):
  ($group | group_by(serieskey) | map(sort_by(.ts | tonumber))) as $series |
  ($group | map(.ts | tonumber) | min) as $t0 |
  (restart_marks($series; $t0)) as $marks |
  $series | .[] |
  .[-1] as $l |
  (map(.val | tonumber)) as $vals |
  ($marks[.[0] | serieskey] // "") as $mark |
  "  \($l.service)  \($l | dims)\($mark)",
  "    \($vals | sparkline)  latest \(fmt($l.val | tonumber; $l.unit))"
  + "  (\($vals | length) points)";

# --- histogram: bucket distribution of the latest point per series ---
def render_hist($group; $width; $cmax):
  ($group | group_by(serieskey) | map(sort_by(.ts | tonumber))) as $series |
  ($group | map(.ts | tonumber) | min) as $t0 |
  (restart_marks($series; $t0)) as $marks |
  $series | .[] |
  .[-1] as $l |
  ($marks[.[0] | serieskey] // "") as $mark |
  $l.histogram as $h |
  ($h.explicitBounds // []) as $bounds |
  ([$h.bucketCounts[]? | tonumber]) as $cs |
  (["≤ \($bounds[0] // "∞")"]
   + ([range(1; $bounds | length)] | map("\($bounds[. - 1]) – \($bounds[.])"))
   + ["> \($bounds[-1] // "∞")"]) as $labels |
  "  \($l.service)  \($l | dims)\($mark)  count=\($h.count // "?")",
  (range(0; $cs | length) | . as $i |
   "    \($labels[$i] | . + " " * (14 - length)) │"
   + bar($cs[$i]; $cmax; $width) + " \($cs[$i])");

def render($width):
  group_by(.name) | .[] |
  . as $group |
  $group[0] as $m |
  "",
  "\($m.name)   [\($m.unit // "-")]  \($m.kind)\(if $m.temporality and $m.kind != "gauge" then ", \($m.temporality)" else "" end)",
  (if $m.kind == "histogram"
   then ($group | map(.histogram.bucketCounts[]? | tonumber) | max) as $cmax |
        render_hist($group; $width; $cmax)
   elif $m.kind == "sum" then render_sum($group; $width)
   else render_gauge($group; $width)
   end);
