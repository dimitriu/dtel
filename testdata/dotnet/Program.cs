using System.Diagnostics;
using System.Diagnostics.Metrics;
using Microsoft.Extensions.Logging;
using OpenTelemetry;
using OpenTelemetry.Logs;
using OpenTelemetry.Metrics;
using OpenTelemetry.Resources;
using OpenTelemetry.Trace;

using var traces = Sdk.CreateTracerProviderBuilder()
    .SetResourceBuilder(ResourceBuilder.CreateDefault().AddService("checkout"))
    .AddSource("dtel.tests").AddOtlpExporter().Build();
using var metrics = Sdk.CreateMeterProviderBuilder()
    .AddMeter("dtel.tests").AddOtlpExporter().Build();
using var logs = LoggerFactory.Create(b => b.AddOpenTelemetry(o => o.AddOtlpExporter()));
using var source = new ActivitySource("dtel.tests");
using var meter = new Meter("dtel.tests");
using var span = source.StartActivity("checkout");
meter.CreateCounter<long>("orders").Add(1);
logs.CreateLogger("checkout").LogError("payment failed");
// Dispose in reverse order to exercise the SDK's normal shutdown flush.
