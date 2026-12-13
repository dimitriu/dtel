def require($condition; $message):
  if $condition then . else error($message) end;
def tail($text): .traceparent | endswith($text);
def services_present:
  .services == ["dotnet_demo-audit-service", "dotnet_demo-reporting-service"];
def dependency_edge:
  .correlation_id as $correlation
  | any(.cross_service[];
        .from == "dotnet_demo-reporting-service" and
        .to == "dotnet_demo-audit-service" and
        .upstream_kind == "CLIENT" and
        .downstream_kind == "SERVER" and
        .downstream_correlation == $correlation);
def success:
  .status == 200 and .marker_is_server_parent and services_present and
  dependency_edge and .matched_logs > 0 and .error_log_count == 0 and .error_spans == [];
def outage:
  .status == 500 and .marker_is_server_parent and .cross_service == [] and
  .services == ["dotnet_demo-reporting-service"] and
  any(.error_spans[]; .name == "BuildReport") and
  any(.error_log_links[]; .operation == "call audit-service" and .span_status == "ERROR");
def positive_series($name; $dimensions):
  any(.metric_series[]; .service == "dotnet_demo-reporting-service" and
      .name == $name and .dimensions == $dimensions and .value > 0);

require(.signal_counts == ($report | {logs, spans, metrics}); "slice counts differ from the final report")
| require(.signal_counts.logs > 0 and .signal_counts.metrics > 0; "missing logs or metrics")
| require(([.phases[] | {name: .phase, trace_id, span_id: .marker_id}] | sort_by(.name)) ==
           ($markers | map({name, trace_id, span_id})); "request context differs from marker context")
| require(positive_series("dotnet_demo.requests"; {operation: "BuildReport", outcome: "success"});
          "missing cumulative success counter")
| require(positive_series("dotnet_demo.operation.duration"; {operation: "BuildReport", outcome: "success"});
          "missing success latency histogram")
| if $mode == "baseline" then
    require([.phases[].phase] == ["healthy"] and all(.phases[]; tail("-01") and success);
            "baseline did not produce the expected cross-service trace")
  else
    require([.phases[].phase] == ["healthy", "outage", "recovery"] and
            [.phases[].status] == [200, 500, 200]; "incorrect incident HTTP outcomes")
    | require(positive_series("dotnet_demo.requests"; {operation: "BuildReport", outcome: "failure"});
              "missing cumulative failure counter")
    | require(positive_series("dotnet_demo.operation.duration"; {operation: "BuildReport", outcome: "failure"});
              "missing failure latency histogram")
    | if $mode == "incident" then
        require(all(.phases[]; tail("-01")) and (.phases[0] | success) and
                (.phases[1] | outage) and (.phases[2] | success);
                "missing trace relationships, error joins, or recovery")
        | require((.phases[0].cross_service[0].downstream_instance) and
                  (.phases[2].cross_service[0].downstream_instance) and
                  (.phases[0].cross_service[0].downstream_instance !=
                   .phases[2].cross_service[0].downstream_instance); "audit instance did not change")
      elif $mode == "unsampled" then
        require(all(.phases[]; tail("-00") and .span_count == 0 and .unmatched_logs > 0);
                "unsampled requests did not retain logs while dropping spans")
      else
        error("unknown workload")
      end
  end
| {workload: $mode, verified: true, signal_counts, statuses: [.phases[].status]}
