# Trace waterfall renderer (prototype)
# Input: slurped array of dtel span rows belonging to ONE trace.
# Output: ASCII tree + timing waterfall, one line per span.

# depth of a span via parent chain; $byid maps span_id -> span
def depth($s; $byid):
  if ($s.parent_id != null and ($byid[$s.parent_id] != null))
  then 1 + depth($byid[$s.parent_id]; $byid)
  else 0
  end;

# depth-first ordering from roots; children sorted by start time
def walk($s; $byid; $children):
  $s,
  (($children[$s.span_id] // []) | .[] | walk(.; $byid; $children));

def render($width; $namew):
  (map(.start_ts | tonumber) | min) as $t0 |
  (map((.start_ts | tonumber) + (.duration_ns | tonumber)) | max) as $t1 |
  ([.[] | {key: .span_id, value: .}] | from_entries) as $byid |
  (group_by(.parent_id)
   | map({key: (.[0].parent_id // ""),
          value: (sort_by(.start_ts | tonumber))})
   | from_entries) as $children |
  ([.[] | select(.parent_id == null or ($byid[.parent_id] == null))]
   | sort_by(.start_ts | tonumber)
   | [.[] | walk(.; $byid; $children)]) as $ordered |
  $ordered |
  map(. + {depth: depth(.; $byid)}) |
  .[] |
  . as $s |
  (($s.start_ts | tonumber) - $t0) as $off |
  ($s.duration_ns | tonumber) as $dur |
  (if $t1 > $t0 then $off / ($t1 - $t0) else 0 end) as $f0 |
  (if $t1 > $t0 then ($off + $dur) / ($t1 - $t0) else 1 end) as $f1 |
  ("  " * $s.depth + (if $s.depth > 0 then "└─ " else "" end)) as $indent |
  ($s.name | if length > ($namew - ($indent | length))
            then .[0:($namew - ($indent | length) - 1)] + "…"
            else . end) as $name |
  ($name + " " * ($namew - ($indent | length) - ($name | length))) as $padded |
  ([$f0 * $width | floor, 0] | max) as $c0 |
  (([$f1 * $width | ceil, ($c0 + 1)] | max) | if . > $width then $width else . end) as $c1 |
  (" " * $c0 + "█" * ($c1 - $c0) + " " * ($width - $c1)) as $bar |
  ($dur / 1000000 * 10 | round / 10 | tostring) as $ms |
  "\($indent)\($padded) \($s.kind[0:8] | . + " " * (8 - length)) \($s.status[0:6] | . + " │" + $bar + "│ " + (" " * (8 - ($ms | length))) + $ms + " ms")";
