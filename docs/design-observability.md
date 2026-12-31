# Observability — why it is built this way

The decisions behind what [Observability](observability.md) describes, each with what it was weighed against. That page is the reference; this one is for whoever wants to change the design.

**OpenTelemetry as the model, not as the only pipe.** The alternative to a standard is a private vocabulary every reader has to learn and every backend needs an adapter for. OpenTelemetry has conventions for this domain — MCP tool calls, HTTP and database clients — and the MCP specification itself points to it. But mux is a single binary on a laptop as often as a service in a container, and it has to be fully observable with nothing else running. So the model and the export are OpenTelemetry, and the local journal is a first-class sink of the same spans rather than a second mechanism next to them.

**The SDK is always linked and always running; export is opt-in.** Other gateways run a no-op tracer until an endpoint is configured. mux runs the real one, because the journal is fed by its spans: journal and export cannot drift apart, and context propagation, batching and the wire format are the SDK's to maintain. The price: the OpenTelemetry Go SDK with the OTLP/HTTP exporters adds about 5 MB to a stripped binary of 30 MB, ties the minimum Go version to the SDK's, and pulls newer versions of `golang.org/x/*`. The log exporter (`otlploghttp`) is still at version 0.x. gRPC export is left out: OTLP over HTTP reaches every collector.

**The provider is not registered as OpenTelemetry's global one.** A dependency that happens to be instrumented should not start writing into the journal.

**Two files instead of one.** Activity and diagnostics have different readers and different rates: a person asking what the agent did should not have to filter out tunnel keepalives, and a diagnostic log that fills up during a noisy hour should not push the activity of the last days out of the rotation.

**A journal format of its own, not OTLP in a file.** OpenTelemetry describes a file format — OTLP as JSON Lines — but it is a placeholder in the specification, takes one signal per file, and has no implementation in the Go SDK. More to the point, it is a transport encoding: a tool call in it is several envelopes around attribute lists. The journal is read by people, by `jq` and by the desktop app, so it has the shape of the question it answers.

**JSON Lines on disk, text on the terminal.** The files are read by the command line and the desktop app, both of which filter by field; parsing text back into fields would make the text format an interface. A person reads through `mux logs` or on stderr.

**One record per call, operations nested, and a start line.** A journal with one line per span would be the more literal image of a trace, but every reader would have to join spans back into calls. Nesting keeps a record complete in itself. The price is that the operations of a call are in memory until it ends — so they are capped — and that a call which never ends would leave nothing; the start line is what covers that.

**Shared files, a lock, copy and truncate.** Several instances write the same files, so that there is one place to look. A rotation therefore cannot rename the live file — other instances have it open, and on Windows the rename fails — and copies and truncates instead, under a lock of the operating system that every write holds in shared mode. A lock file created and deleted by hand would be left behind by a crash; this one ends with its process.

**Names by default, a summary on request.** A journal that says `tracker_update_issue` without saying which issue does not answer every question it exists for, and a first version made the summary the default for that reason. But what keeps a credential out of a summary is pattern matching over text mux does not understand, and every review of it found a form that got through. A default has to hold without that: so the default records what was called and nothing of what was said, which is also the rule the OpenTelemetry conventions for tool calls give ("SHOULD NOT capture them by default, but SHOULD provide an option for users to opt in"). `summary` keeps what identifies and drops what was written, `full` keeps what was passed; both are a decision of whoever owns the machine. Not built: a mode in between that keeps only what is cleaned by rule — a URL without its query values, a statement without its literals — and leaves out what only the patterns guard.

**Error texts are content.** They are written by whoever failed — a remote system, a library that quotes the full request URL — so they are reduced to their first line and redacted before they are recorded, and not exported unless content is.

**The redaction is one package, and a net.** Everything that turns text from outside into text for a record is in `internal/redact`, so the log, the journal and the export cannot disagree about what a credential looks like. It works on text it does not understand — any shell, any service's way of passing a key — and catches the forms someone thought of. Where mux knows instead of guessing, it does not rely on it: an argument a tool declares secret, a body, a result.

**Readers take the lock.** A reader that walked the files while a rotation moved them returned lines twice, or halves of them. Readers now hold the shared lock while they read the live file and open the older generations under it. A rotation does not wait for them or for writers: it takes the lock in a moment when nobody holds it and tries again a tenth of a second later when there was none — so a file under constant reading or writing can grow past its limit until there is a pause.

**No endpoints for the records.** An earlier draft served the journal and the log on the loopback listener, for a headless instance and for scripts. The listener answers every program on the machine, and an agent can be made into one — through an `http` connection, a redirect, a proxy. The files have an owner and a mode; the command line reads them wherever a script runs, with `--json` for what a script wants.

**The database is the judge of a read.** mux once counted the statements of a `query` itself and looked for the forms that write. Every dialect has comment and quoting rules of its own, and each difference between mux's reading and the server's was a way through. Now the server decides — a prepared statement in a read-only transaction — and mux's own scanner only prepares the statement for the record.

**Refusal is an outcome.** "The agent tried something the connection does not allow" is a different fact from "something broke", and the difference is the reason guards exist. It costs every guard one call.

**Export needs to be asked for by name.** The standard variable `OTEL_EXPORTER_OTLP_ENDPOINT` would be the obvious switch. A stdio instance, though, is a child process of an agent, and inherits a variable that was set for the agent. Activity is data about the user; where it goes is decided for mux, not inherited.

**No trace headers to HTTP APIs.** Propagation is for systems that take part in the trace. Upstream MCP servers do, by the convention; an API that is merely called does not.

**No metrics yet.** Durations, counts and error rates can be derived from the spans by a backend, and locally from the journal. A metrics signal is worth adding when someone needs aggregates without traces; the name is ready (`mcp.server.operation.duration`).

**Not built, on purpose:** changing the log level of a running instance; a time limit for the journal next to the size limit; telemetry settings delivered by provisioning; a way for agents to read the journal through MCP.
