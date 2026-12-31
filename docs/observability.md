# Observability

mux sits between an AI agent and the systems it works on. This page describes what mux records about that work, where the records are, how to read them, and the rules the code follows so they stay consistent. Why it is built this way is on a page of its own: [design decisions](design-observability.md).

- [Three questions](#three-questions)
- [The model](#the-model)
- [Activity](#activity)
- [The diagnostic log](#the-diagnostic-log)
- [Reading the records](#reading-the-records)
- [OpenTelemetry](#opentelemetry)
- [Configuration](#configuration)
- [What is recorded, and what is not](#what-is-recorded-and-what-is-not)
- [Upgrading from a version before 0.59](#upgrading-from-a-version-before-059)
- [Rules for code](#rules-for-code)

## Three questions

| Question | Record | Read it with |
|---|---|---|
| What did the agent do through mux — which tools, on what, with what result? | **Activity**: one record per tool call | `mux activity`, the **Activity** view of the desktop app |
| What did that one call do — which requests, statements, commands, files? | The **operations** inside the record of the call | `mux activity show <id>`, opening a row in the desktop app |
| What is mux itself doing — starting, bringing tunnels up, registering connections, failing at it? | The **diagnostic log** | `mux logs`, the **Log** view of the desktop app |

All of it works with nothing but mux: the records are files on the machine that runs it. Sending them to a collector as well is optional, see [OpenTelemetry](#opentelemetry).

Words used on this page: an **instance** is a running mux process — the desktop app, a headless server, or a **stdio instance** started by an MCP client with its stdin and stdout as the transport. A stdio instance that finds another instance already serving on the machine does not do the work itself but relays to it; that is the **bridge** (`stdio_proxy`, see [configuration](configuration.md)). The **loopback listener** is the HTTP server every non-stdio instance runs on `127.0.0.1` for `/mcp` and `/health`.

## The model

mux follows the OpenTelemetry data model:

- A **tool call** is a span. It is the root of its own trace unless the client sent trace context; then it continues the client's trace, and one trace holds every call of one piece of the client's work. Either way the call has an ID of its own — its span ID — and that is what identifies it everywhere on this page.
- Everything mux does to carry a call out is a **child span**: an HTTP request, a SQL statement, an SSH command, a mail session, a call to an upstream MCP server. Things that happen at a moment — a file written to disk, a refusal, a note — are **span events**. In the journal, child spans and events together are the **operations** of a call, in the order they started.
- A **diagnostic line** is a log record with a level, a component and attributes. Written while a call is served, it carries the trace and span ID of that call.

The code is instrumented once. Where the records go is a matter of sinks:

```
tool call ──► span, child spans, events ──┬─► activity journal   activity.jsonl   always
                                          ├─► one line per call   in the log       unless switched off
                                          └─► OTLP traces         collector        if configured

logger    ──► log record ─────────────────┬─► log file            mux.log          always
                                          ├─► stderr              text or JSON     see below
                                          └─► OTLP logs           collector        if configured
```

Both files are JSON Lines and live in the log directory: `$XDG_STATE_HOME/mux/` (default `~/.local/state/mux/`), on Windows `%USERPROFILE%\.mux\logs\`. Every instance on the machine appends to the same two files; a record says which process wrote it. Each file is bounded: when it reaches 10 MB its content moves to `<name>.1` and up to four older generations are kept (`.1` to `.4`), so a file with its history takes at most 50 MB. Next to each file is a `<name>.lock`, which the instances use to keep a rotation from losing lines. A line counts once its newline is written: a reader leaves what stands behind the last newline of a file, so that it never sees half a line of a write in progress. `mux activity --path` and `mux logs --path` print where the files are on this machine.

The journal is a record for the owner of the machine. It is written as calls happen, before the agent has its answer, and it is not tamper-proof: whoever can write the files can change them, and there is no checksum chain. A write that fails — a full disk — does not stop the call. It is reported as an `ERROR` in the log and on stderr, at most once a minute, and until someone makes room the calls are on record in the memory of their instance only: the last 500 of them, gone with the process. The desktop app shows them with the rest; the command line reads the files and does not. When the log file itself cannot be written, its records go to stderr alone. A file or a directory that is removed while an instance runs is made anew at the next record.

The lock is the operating system's. On a file system that has none — some network mounts — one instance works as usual; several at once are not supported there, because a rotation in one may lose the lines another writes meanwhile.

## Activity

### One call, two lines

When a call starts, mux appends a **start line**; when it ends, the **record** of the call. The two share their span ID. The start line is what remains of a call that never ends — because it hangs, or because the process dies under it. A reader that finds a start without a record shows the call with the outcome `unfinished`: it is still running in some instance, or that instance died. An instance that shuts down in an orderly way — a signal, quitting the desktop app — writes the records of its running calls itself, with the outcome `interrupted` and with the operations they had carried out until then; one that was still under way is marked `unfinished`. A stdio instance whose client closed its input serves the calls it has to their end and then stops; one that is stopped by a signal gives them three seconds first, and the answers of those that ended in time a moment to be written.

```json
{"v":1,"event":"start","time":"2026-01-02T15:04:05.120Z","trace_id":"5b8aa5a2d2c872e8321cf37308d69df2","span_id":"051581bf3cb55c13","tool":"tracker_get_issue","connection":"tracker","connection_type":"youtrack-rest","access":"read","client":{"name":"claude-code","version":"2.1.0"},"arguments":{"issue":"DEMO-42"},"pid":4711,"run":"9f2c1a07"}
{"v":1,"time":"2026-01-02T15:04:05.120Z","trace_id":"5b8aa5a2d2c872e8321cf37308d69df2","span_id":"051581bf3cb55c13","tool":"tracker_get_issue","connection":"tracker","connection_type":"youtrack-rest","access":"read","client":{"name":"claude-code","version":"2.1.0"},"duration_ms":412,"outcome":"ok","arguments":{"issue":"DEMO-42"},"result":{"bytes":2311},"operations":[{"kind":"http","name":"GET","target":"tracker.example.com:443","offset_ms":3,"duration_ms":398,"status":200,"bytes":2290,"detail":"https://tracker.example.com/api/issues/DEMO-42?fields=REDACTED"}],"pid":4711,"run":"9f2c1a07"}
```

### Fields of a record

| Field | Meaning |
|---|---|
| `v` | Version of the record format, `1`. Readers skip records of a version they do not know and ignore fields they do not know. |
| `event` | `start` on a start line; absent on the record of a call. |
| `time` | When the call started, UTC. The file is in the order calls *ended*. |
| `span_id` | The ID of the call. |
| `trace_id` | The trace the call belongs to. Shared by several calls when the client sends trace context. |
| `parent_span_id` | The client's span this call continues; only with trace context from the client. |
| `tool` | The tool, as the client called it — also when mux has no tool of that name. |
| `connection`, `connection_type` | The connection the tool belongs to. Absent for the tools mux provides itself (vault, configuration, clock). |
| `access` | `read`, `write` or `unknown`, see below. |
| `client` | Name and version the MCP client gave for itself — in the `_meta` of the request (`io.modelcontextprotocol/clientInfo`) or at the start of its session. It tells clients apart; it does not authenticate them. Absent when the client did not say, which is the case for calls after a restart of mux until the client connects anew. Behind the bridge it is the client the bridge serves. |
| `session` | A reference to the MCP session, derived from its ID; not the ID itself. Absent without a session. A stdio instance has one session, and the reference stands for that process. |
| `duration_ms` | How long the call took, by the wall clock: a call that was open while the machine slept took that long. Absent on a start line, and for a call that took less than a millisecond. |
| `outcome` | `ok`, `error`, `refused`, `interrupted`; a reader adds `unfinished`. See below. |
| `error` | For `error`: the headline of the message — its first line, up to where a body begins that a tool put behind it (`…: {"error": …`) — with URLs and credentials redacted, cut to 300 bytes. What follows the headline — the output of a command that was killed, the body of an HTTP error — is a result and is not kept. For the tools that send SQL, whatever the message quotes is replaced by `?`. The values of the secret arguments of the call are replaced in it, see [Arguments](#arguments). An error that is nothing but what the far side sent reads `(an answer of N bytes, no message)`. Absent with `arguments = "names"`. |
| `refusal` | For `refused`: the reason as a code — `read_only`, `policy`, `protected`, `path`, `locked`. The wording is the `refusal` operation of the call. |
| `arguments` | What the agent passed, as far as the [arguments setting](#arguments) keeps it. |
| `result` | `bytes`: the size of what the call returned (text and encoded data). `truncated`: mux cut the result at a size limit and told the agent so. Absent `truncated` says nothing for proxied tools, whose results mux passes on as they are. |
| `upstream_errors` | How many operations of the call failed, whatever the tool made of it — counted whether or not the operation is among those the record keeps. |
| `operations`, `operations_dropped` | See below. |
| `origin`, `name` | `origin` is `mux` for a record without a tool call behind it, `name` then says what it was. See [Outside a tool call](#outside-a-tool-call). |
| `pid`, `run` | The process that wrote the record, and an ID that process chose at its start — a PID alone repeats, and in a container it is always 1. |

### Outcome

| Outcome | Meaning |
|---|---|
| `ok` | The tool returned a result. |
| `error` | The tool returned an error result, failed with an error, or panicked; also a call to a tool that is not registered (`error` is then `tool is not registered`). A call the client cancelled or that ran into a timeout is an `error` whose text says so. |
| `refused` | mux did not carry the call out because a rule of the connection forbids it: a statement on a read-only connection, a command outside the allow list, a protected field, a path in mux's own directories. The action was not carried out. |
| `interrupted` | The call was running when its instance shut down. |
| `unfinished` | Not written, only shown: the journal holds the start of the call and not its end. |

A tool that a read-only connection does not offer at all is not registered, so a call to it is an `error`, not a refusal. Such a record has no connection — mux does not know which one was meant — and has the arguments, summarized by the general rules.

A call can be `ok` and still have gone badly on the far side: several tools hand an upstream `HTTP 404` back to the agent as text, and a command that exits with 1 is a result like any other. The record counts such operations in `upstream_errors`. The switch for calls with errors — `--errors`, **Errors** in the desktop app — selects the calls with the outcome `error`, `refused` or `interrupted`, *and* those with `upstream_errors` above zero. That includes the 404 an agent expected and the `grep` that found nothing; it is a list of what to look at, not of what went wrong.

### Access

Every tool mux implements declares whether it only reads (`read`) or may change something (`write`). A write is something that outlasts the call: a record changed, a message sent, a file written, a job that keeps running at a provider, a session opened, a setting of mux itself. That a call costs money does not make it a write — a search or a scrape is `read`, a crawl that runs on as a job is `write`.

Some tools cannot say it once for all their calls, and the single call decides:

- A generic tool declares `write` and narrows the call where it can tell. `ssh exec` is `write`, because mux cannot know what a command does; only a dry run, which sends nothing, is `read`.
- A reading tool that takes `output_file` or `output_dir` writes a file on the machine mux runs on when it is given a path. Such a call is a `write`; with no path, or with `"blob"`, it is a `read` — unless it wrote a file all the same: a stdio instance has no blob store and puts such a result into its output directory, and a call that wrote a file on this machine is a `write` whoever chose the path.
- The `query` tool of a database connection is `read`. The statement runs where the database itself refuses a write: in a read-only transaction on MariaDB and PostgreSQL, behind a check of its first word on ClickHouse, which has no such transaction. Which statements that turns away, and what `execute` does with them, is under [Reading and writing on a database connection](connections.md#reading-and-writing-on-a-database-connection).

Tools of an upstream MCP server are recorded with what that server declares (`readOnlyHint`), and as `unknown` when it declares nothing.

mux tells the client the same through the tool's `readOnlyHint`: `true` for a tool that declares `read` and takes no path to write to, `false` for every other.

"Calls that may have changed something" — `--writes`, the **Changes** switch — is every call that is not `read`, so `unknown` is included.

### Operations

| Kind | One per | Fields used |
|---|---|---|
| `http` | HTTP request to an API. Each attempt is a request of its own: a repeated request shows as two operations. | `name` method, `target` host:port, `status`, `bytes` of the response, `detail` URL without credentials, with every query value replaced by `REDACTED` and token-like path segments replaced |
| `mcp` | call forwarded to an upstream MCP server (recorded as such, not as its HTTP requests) | `name` the upstream's tool name, `target` host:port |
| `db` | SQL statement sent over a database connection (a statement sent through an HTTP API, as with Supabase, is the `http` request it is) | `name` first keyword of the statement, `target` database, `rows` returned or changed, `detail` the statement with every literal replaced by `?` |
| `ssh` | command or file copy on a host | `name` exec, upload or download, `target` user@host:port, `exit_code`, `bytes` (stdout, or the file), `stderr_bytes`, `detail` the command line with credentials replaced, `refused` when a rule stopped it |
| `mail` | IMAP or SMTP session | `name` protocol, `target` host:port |
| `file` | file written on the machine running mux | `target` path, `bytes` |
| `refusal` | rule that stopped the call | `name` the code, `detail` the message the agent got |
| `note` | something else worth a line: a result cut at a limit, a fallback taken | `detail` |

Every operation has `offset_ms` (from the start of the call) and, where it took time, `duration_ms`; a failed one has `error`, the headline of its message, redacted like the error of a call. With `arguments = "names"` an operation keeps what it was done to and how it ended — kind, name, target, sizes, codes — and neither `detail` nor the text of an error. An operation that was still under way when the call ended or was interrupted has `"unfinished": true` and the time it had been running; if it ends later, how it ended is a record of its own (see [Outside a tool call](#outside-a-tool-call)).

A record is bounded, and what an audit asks for goes last:

- A call keeps its first 200 `http`, `mcp` and `note` operations — a tool that polls for minutes records the first 200 — and its first 2000 statements, commands, mail sessions and files. The refusal is kept in any case. What is not kept is counted in `operations_dropped`.
- A command line is kept up to 4 KB, a statement up to 2 KB, a URL up to 1 KB; longer ones are cut and marked.
- A record is one line of at most 256 KB. One that would be longer gives up, in this order and only as far as needed: its requests and notes, the length of the details of what is left, the newest of the remaining operations, and last its arguments.

Not recorded as operations: traffic inside a connection that is not a request of its own — frames on a WebSocket once it is open, the handshakes and keepalives of a database or SSH connection, DNS, the tunnels.

### In flight

The calls an instance is serving right now are in its memory. The desktop app shows them at the top of the Activity view. Calls running in *other* instances are visible to everyone as `unfinished`, from their start line.

### Outside a tool call

A connection sometimes talks to its service without a call behind it — it refreshes a token, for instance. Such a request is recorded on its own, as a record with `"origin": "mux"` and the request as its one operation. A request that outlives the call that started it ends up here too. `mux activity` leaves these records out unless asked (`--all`); the desktop app shows them.

What mux does for itself — fetching provisioning, checking for an update, sending an approval notification, the **Test** button — is in the diagnostic log, not in the journal.

### Arguments

What an agent passed to a tool is the most useful part of the record and the most sensitive. `[activity] arguments` decides how much of it is kept:

| Value | The record holds |
|---|---|
| `names` (default) | Only the names of the arguments — and nothing else that was said: an operation is recorded without its URL, statement or command line, and errors, refusals and notes without their text. |
| `summary` | Every argument by name, and of its value what says what the call was about — see the rules below. |
| `full` | Every argument as passed, up to 16 KB per call; a call with more is recorded as its summary. Secrets are still replaced, and a URL still loses its credentials and query values; everything else — bodies, texts, statements — is kept. This makes the journal a second copy of whatever agents send through mux. |

The default records what was called and nothing of what was said: the values of arguments are content, and content is recorded when the owner of the machine asks for it. That is the rule OpenTelemetry gives for tool calls — arguments and results are opt-in there — applied to the local file as well. With the default, the journal answers which tool ran on which connection, for which client, how it ended and what it reached; which issue, which mail or which statement it was about takes `arguments = "summary"`. The examples on this page show records as `summary` writes them.

The rules of `summary`, by the name of the argument. A name is read by its words — split at `_`, `-`, `.` and where a lower-case letter meets an upper-case one — in any case, also inside objects:

| Class | Names | Kept |
|---|---|---|
| secret | a word of the name is, or contains, `password`, `passwd`, `passphrase`, `passcode`, `secret`, `token`, `apikey`, `privatekey`, `sshkey`, `accesskey`, `encryptionkey`, `credential`, `authorization`, `cookie` or `signature`; or is `pwd`, `pass`, `pw`, `dbpass`, `userpass`, `creds`, `bearer`, `jwt`, `psk`, `otp`; `auth` or `dsn` as the last word, `auth_header`; `key` after another word, unless that word says what the key names (`api_key`, `STRIPE_KEY` — not `issue_key`, `primary_key`, or `key` alone); `keys` after a word that says they are credentials (`api_keys`, `private_keys`, `ssh_keys` — not `max_keys`, `authorized_keys`); `connection_string`; a number at the end of a word does not count (`apiKey1`). Also `header(s)`, `code`, `device_code`, `auth_code`, `verification_code`, `pin`, `basic_suffix`; and whatever a tool declares as secret. Not secret, although they hold one of these words: `host_key`, `verify_jwt`, `token_header`, `token_scheme`, `token_type`, `token_url`, `token_endpoint`, `page_token`, `next_page_token`, `max_tokens` and its like — how a connection authenticates, the cursor of a list, a limit | `"[redacted]"`. A secret name on a list or an object covers everything in it. In a pair of `name` (or `key`) and `value`, a secret name redacts the value. |
| environment | `env`, `envs`, `environment`, `env_vars`, `variables`, as an object | the names of the variables; every value `"[redacted]"` |
| content | names that are or end in `body`, `text`, `html`, `content`, `comment`, `description`, `note(s)`, `prompt`, `task`, `input`, `expression`, `stdin`, `message`, `instruction(s)`, `zonefile`, `schema`, `form_fields`, `session_options`, `user_data`, `script`, `code_block`, `markdown`, `payload`, `data` | its size: `"(1280 characters)"`, `"(3 fields)"` |
| URL | names that are or end in `path`, `url`, `urls`, `uri`, `endpoint`, `href`, `link` | the value without user and password, with query values and token-like path segments replaced. Longer than the 120 bytes of a text it is kept up to 1 KB when it is a plain `http(s)` URL or path — segments of letters, digits and `._~%@+-` — and otherwise as its size, as a call's URLs are when they do not fit into its summary together. A fragment stays when it is a place in a document or part of a file name; one that carries values (`#access_token=…`) loses them |
| statement | `query`, `sql`, `statement` — always for the tools of a database connection, elsewhere when the value begins like a SQL statement | the statement with every literal replaced by `?` and comments removed, up to 2 KB |
| command | `command`, `cmd`, `args`, `argv`, `arguments` | the command line with credentials replaced, up to 4 KB. A command given as a list — of texts, numbers and booleans — is joined into the line it stands for first: a password is recognizable next to its flag, not as an item of its own. |
| everything else | | a text of at most 120 bytes on one line as it is, with credentials inside it replaced; a longer or multi-line text as its size; numbers, booleans and null as they are; lists and objects up to 8 entries and 3 levels deep |

The names of arguments come from the client like their values: they are recorded up to 64 bytes, without control characters, and pass the same replacement.

**A secret that is passed twice.** The value of an argument of the secret class is replaced wherever else the record of the call repeats it — in the other arguments, in the operations (their URLs, statements, command lines and errors), in notes and refusals and in the error of the call — also as a URL or a quoted text writes it. Such a value is one of six characters or more, wherever in the arguments it stood — in a JSON or form document or in the query or fragment of a URL included, when it is passed as a text of up to 256 KB. One of the plain words a credential is called by (`password`, `token`) or the name of a program is no such value: `password` under `auth` stands in every other text. A value that could itself be the name of a credential (`PGPASSWORD` under `secret_name`, but also a password like `MyPassword2024`) is replaced after the patterns below have run, so that they find what stands behind it as a name; the record then shows `[redacted]=[redacted]`.

"Credentials inside a value" are what looks like one whatever the argument is called:

- a name of the secret class with its value — `password=…`, `"api_key": "…"`, `DB_PASS='…'`, `token => …`, `env["API_KEY"] = …`, `<password>…</password>` — also quoted, also as JSON inside a string. In detail:
  - A list or an object under such a name goes whole, and so do the lines of a YAML block (`password: |`). A pair written as two — `"name": "DB_PASSWORD", "value": "…"` — is read as one.
  - The value is a word as a shell reads it — quoted and unquoted pieces up to the next blank, a comma inside it included — and may stand on the lines below when they are indented and are not names with values of their own. A value in quotes may run over lines; a quote that opens the value and is never closed takes the rest of its line.
  - `NAME= command …` — a blank behind the `=` and more than one word behind that — is an empty value in front of a command; a single word there is taken for the value.
  - A value that ends in `=` or `:` names another value, which goes with it (`sed 's/PASSWORD=.*/PASSWORD=new/'`), and behind a word that says how to read a credential (`token: Bearer …`) the credential goes too.
  - An unquoted value ends at its first blank, also inside a quoted text: in `ssh prod 'DB_PASS=x ./deploy.sh'` the rest is the command, and so the tail of `"password=my secret"` stays — unless the quoted text is the argument of an option that takes a pair (`-e`, `--env`, `-d`, `--data`, `-F`, `--form`, `--set`, `--build-arg`).
  - Two things that look like such a pair are left alone, both only behind a colon: a source file with a line number (`token.go:42:`), and a name in front of what is wrong with it (`/etc/passwd: permission denied`, `password: is required`);
- a flag of that kind with its value: `--password …`, `--token=…`, `--api_key …`, `--apiKey …`, `-Password …`, also as items of a list (`["--password", "…"]`) — not a flag that takes none (`--no-password`, or one followed by the next flag);
- a header that carries a credential, to the end of its line or of the quotes it stands in: `Authorization: …`, `Cookie: …`, `X-Api-Key: …`;
- in a URL of any scheme: user and password, the value of every query parameter, a path segment that looks like a token; also a query string that stands alone;
- a JSON Web Token, a private key block, `Bearer …` and `Basic …`, the password in SQL that sets one (`IDENTIFIED BY '…'`, `PASSWORD '…'` in a statement that creates or alters a user or a role, or directly behind `WITH`, `LOGIN` or `ENCRYPTED`, `SET PASSWORD … = '…'`), tokens with a known prefix (`sk-…` with a digit in it, `ghp_…`, `glpat-…`, `xoxb-…`, `AKIA…` and others);
- a password that only its program gives away: `mysql -p…`, `sshpass -p …`, `curl -u …`, `redis-cli -a …`, `docker login -p …` — quoted or not, attached to the flag or behind it. The program is looked for wherever its name stands as a word of its own — at the start of a command, inside `$(…)`, in the argument of `sh -c` or `ssh`, in a line of JSON, in an error that quotes the command — and its password in the words of its command, up to the `|`, `&&` or `;` that ends it: `curl … && sudo -u postgres psql` loses nothing. A word of that command that is a command line itself — what `sh -c`, `ssh` or `docker exec` is given — is read as one, and a text in quotes may run over lines. The name of a program as an argument of another command (`ssh mysql -p2222`) is taken for the program.

The same replacement runs over every command line, every error text and every note that is recorded. A SQL statement is read by a scanner that knows where a literal ends in the dialect of the connection — backslash escapes, dollar quotes, the two meanings of a double quote — and drops whatever is still open at the end of the statement. A text is searched up to 64 KB; what lies beyond is cut.

The summary of one call is at most 4 KB. Arguments that exceed it are reduced to their names and sizes, and the list of names that `names` keeps has the same limit.

These rules err on both sides. A recipient, a subject line, an issue title are short one-line texts and are kept: they are what the owner of the machine wants to find the call by. A secret under a name nobody thought of, and short enough to pass for a label, is kept too. That is why `summary` is a choice and not the default.

Results are never recorded — only their size, whether they were cut, and the headline of the error text of a failed call. That line is written by whoever failed, and a remote system may quote in it a few words of what it was sent.

## The diagnostic log

One record per line in `mux.log`:

```json
{"time":"2026-01-02T14:04:05.120Z","level":"INFO","component":"wireguard","msg":"tunnel started","pid":4711,"tunnel":"office","endpoint":"198.51.100.7:51820"}
```

The first fields are always `time` (UTC, milliseconds), `level`, `component`, `msg`, `pid`, in this order; `trace_id` and `span_id` follow on a record written during a tool call; the attributes come last. An attribute that would collide with one of these names is written as `attr.<name>`.

### stderr

| Instance | stderr gets |
|---|---|
| desktop app, headless server | every record that passes the level, as text — or as JSON, exactly as in the file, with `stderr_format = "json"` |
| stdio instance | records of level `ERROR` only. stdout carries the MCP protocol; the reason for a failed start has to reach the client that launched mux, and nothing else should. |

What an instance logs before it has read its configuration is held back and written once the format is known, so with `stderr_format = "json"` every line is JSON from the first one on. A start that fails before that writes in the format `MUX_LOG_FORMAT` names, or as text.

As text a record reads

```
2026-01-02T15:04:05.120+01:00 INFO  [wireguard] tunnel started tunnel=office endpoint=198.51.100.7:51820
```

Values that contain spaces, quotes, an equals sign or anything that is not a printable character are quoted, so a value from a foreign system cannot pass for a field of its own, start a second line or repaint a terminal.

Under systemd — when `JOURNAL_STREAM` is set — the time is left out, because the journal stamps every line itself, and each line starts with the priority the journal reads (`<3>` error, `<4>` warning, `<6>` info, `<7>` debug), so `journalctl -p warning` works. With `stderr_format = "json"` a line is the record and nothing else; the level is then a field of it and not a priority of the journal.

### Levels

| Level | Used for |
|---|---|
| `ERROR` | Someone has to act: a connection that is configured and not registered, provisioning that failed at startup, a configuration file or a journal that cannot be written, a listener that cannot start, a panic. Tool calls that fail are not errors of mux and are not logged as such. |
| `WARN` | Something is off and mux carries on by itself: a fallback taken, a setting ignored, a request repeated, a command refused. |
| `INFO` | The life of the process at the rate a person can follow: started, configuration loaded, tunnel up, connection registered, secret stored, vault unlocked, a tool call ended, shut down. The default. |
| `DEBUG` | The detail needed to understand one of the above: every tool registered, every secret lookup, every step of a connection test. |

A component can have a level of its own (`[log.levels]`), which is how to look closely at one tunnel without drowning in everything else. Changing a level takes a restart.

### Components

`mux` (start, stop, listeners, registration), `config`, `secrets`, `vault`, `provisioning`, `wireguard`, `ssh-tunnel`, `proxy`, `bridge`, `oauth`, `blob`, `output` (files tools write), `update`, `desktop` (changes made in the desktop app), `test` (connection tests), `activity` (one line per tool call), `telemetry` (export), `google-auth`, `stdlib` (a dependency that logs through Go's standard logger), and the connection type for what a connection says about itself: `imap`, `ssh`, `bunq`, `supabase`, `microsoft-graph`, …

### Attributes

The same thing has the same name everywhere, so one filter finds it: `connection`, `type`, `tunnel`, `tool`, `endpoint`, `host`, `port`, `url`, `path`, `key` (the name of a secret, never its value), `count`, `bytes`, `duration`, `attempt`, `status`, and `err` for an error. The text of an error is written by whoever failed — a library that quotes the URL it could not reach — and passes the replacement of credentials described under [Arguments](#arguments) before it is logged.

### What the log records about activity

So that an installation which ships its stderr to a log collector, and has no trace backend, still sees what its agents did:

- one `INFO` record of component `activity` per ended or interrupted tool call: `tool call tool=… outcome=… duration_ms=… connection=… client=…` (`[activity] log = false` switches it off);
- one record of component `ssh` per command and file copy: the command line, exit code, duration and sizes — `WARN` when it was refused or could not be run; a command that ran and exited with another code than 0 is `INFO`, with its `exit`. With `arguments = "names"` the record has neither the command line nor the text of an error;
- one `INFO` record of component `output` per file a tool wrote: path and size;
- changes to configuration and secrets, by name: `connection added`, `secret stored key=…`, whether an agent made them through a tool or a person in the desktop app.

### Crashes

A fatal runtime error, or a panic nothing recovered, is printed by the Go runtime and bypasses the log. mux has the runtime write it to `crash.log` in the log directory as well, because the stderr of a desktop app or a stdio instance is seen by nobody.

## Reading the records

### Command line

Both commands read the files directly. They start nothing, so they work whether or not an instance is running — which is when a log is needed — and from any terminal on the machine, including a shell inside a container.

```
mux activity                       the last 50 tool calls, oldest first
mux activity -f                    keep running, print calls as they end
mux activity --errors              calls with errors (see Outcome)
mux activity --writes              calls that may have changed something
mux activity --connection tracker  one connection
mux activity --tool '*_send*'      tools matching a pattern (*, ?, [a-z])
mux activity --outcome refused     one outcome
mux activity --client claude-code  one client, by the whole name it gives itself
mux activity --since 2h            since then: 90s, 2h, 3d, 2026-01-02, "2026-01-02 15:04" (local time)
mux activity --until 2026-01-02    until then; a date alone is its first moment
mux activity --trace 5b8aa5a2      the calls of one trace
mux activity --all                 also what connections did outside a call
mux activity show 051581bf         one call in full: arguments, operations, its log records
mux activity --json                the records as JSON, one per line

mux logs                           the last 200 records, oldest first
mux logs -f                        keep running
mux logs --level warn              warnings and errors
mux logs --component wireguard     one component
mux logs --call 051581bf           the records of one tool call
mux logs --trace 5b8aa5a2          the records of one trace
mux logs --pid 4711                the records of one process
mux logs --since 2h --until 1h     a time range
mux logs --json                    the records as JSON
```

Both take `-n <count>` (`0` for all), `--utc`, `--no-color` (also `NO_COLOR`), `--dir <path>` to read the files in another directory — a copy from another machine — and `--path` to print which file they read.

```
TIME            CALL      OUTCOME      DURATION   TOOL                                  ARGUMENTS
01-02 15:04:05  051581bf  ok           412ms      tracker_get_issue                     issue=DEMO-42
01-02 15:04:09  7c3e1f02  refused      1ms        box_exec                              args="rm -rf /"  ← refused (policy): refused: "rm" matches deny_commands entry "rm"
01-02 15:04:12  a41f09c3  ok (1!)      88ms       api_get                               path=/v1/items/7  ← http GET api.example.com:443: 404
```

With the default, `arguments = "names"`, the last column lists the names of the arguments (`issue`), and nothing that was said stands behind the arrow. With `summary`, as shown here, a call that did not go well says why at the end of its line: the rule that refused it, its error, or the first operation that failed. `ok (1!)` is a call that returned a result while one of its operations failed. The arguments stand with the short ones first — a method, an ID, a path in front of a body or a text — and the line is cut where the column ends. Names and values are the agent's text: one that is not a plain word stands in quotes, so that it cannot pass for a second argument or for the end of the line.

A call is named by its ID or the start of it. `show` also takes the start of a trace ID when that names exactly one call.

`--json` prints what mux read from the file, encoded anew: fields this version does not know are not passed on, and characters a terminal would act on are written as `\uXXXX`. `show` says on stderr when the log could not be read and the call is shown without its log records.

Exit codes: `0` when the command did what it was asked, an empty answer included; `1` when what was asked for is not there to be shown — no such call, an ID that fits several, a file that cannot be read; `2` for a wrong invocation.

**From a complaint to the record.** An agent never learns the ID of its call, so "the tool said no an hour ago" is found by what is known about it: `mux activity --since 2h --errors`, narrowed with `--connection`, `--tool` or `--client`, then `mux activity show <id>` for the call and the log records written during it.

Lines in `mux.log` that are not records — text written by an instance of an older version that is still running — are shown as they are, marked with `?`.

### Desktop app (macOS and Windows)

**Activity** lists the newest 200 tool calls, newest first, and follows along: time, tool, a line of arguments, duration, outcome; calls in progress at the top. Switches for errors and changes, a selector for the connection, and the **Activity** button on every connection card opens the list for that connection. A row opens to the call: connection, client, access, times, IDs, the arguments, the operations, the log records written during the call — and keeps up with a call that is still running.

**Log** shows the newest 500 records of the diagnostic log, newest first, with a level selector and a text filter over those records.

For anything older, and for a search through all of it, there is the command line. A file that cannot be read is said to be so — in the lists and in an open call; an empty list means there is nothing.

### HTTP

The records are not served over HTTP. The command line and the desktop app read the files, which only their owner can open; an endpoint on the loopback listener would answer every program on the machine that can reach it, and an agent with an `http` connection is such a program.

One endpoint is kept from earlier versions:

```
GET /audit/ssh      ?connection= &limit=100
```

It returns the SSH operations of all calls, newest first — `time` (when the operation ended), `connection`, `target`, `tool`, `command`, `refused`, `durationMs`, `exitCode`, `bytes`, `stderrBytes`, `error` — as far back as the journal reaches and across restarts. `limit` is capped at 500. A journal that cannot be read is a `500`; one that can be read in part answers with what was read and `"incomplete": true`. The endpoint answers no web page: a request with a foreign `Host` (DNS rebinding) or a cross-site `Origin` is refused.

### Who can read the records

The files are readable by their owner only (mode `0600`), and so is everything that shows them. Recorded text comes, in part, from agents and from remote systems; the command line and the desktop app print it as text only and show what is not printable — control characters, the characters that reorder or hide text — as its code. Handing it back to an agent as context is handing it text another session may have written.

An agent is not one of the readers. mux puts two obstacles in its way:

- Tools neither read nor write mux's own directories — the configuration directory, which holds the credentials, the configuration file wherever `--config` put it, and the state directory with the log, the journal and the blob store. A path there in a tool argument is refused, also when it is reached through a link and also before the directory exists. Otherwise a tool that writes files could plant records in the journal or a configuration for the next start, and one that uploads files could send the journal or the credentials somewhere. The directory a stdio instance writes results to (`output`) stays usable.
- Tools do not call mux's own listener: a request to its port on a loopback address is refused — in whatever spelling, and under a name, that the resolver of the machine reads as one; a name on that port that takes more than five seconds to resolve is refused as well. `/mcp` does not answer a web page from elsewhere: a request whose `Origin` is not this machine is refused, a browser extension included; a page served from this machine may call it.

These are obstacles, not a boundary. A request that reaches the listener by another road — a proxy on the machine, a name that changes what it resolves to between the look and the connection — is not stopped by the second rule, which is why the records are not behind the listener at all. And a shell is a different matter altogether: an `ssh` connection to the machine mux runs on can read whatever its account can.

## OpenTelemetry

### Names

Spans and attributes follow the OpenTelemetry semantic conventions wherever there is one; what has none lives under `mux.*`.

| What | Span | Attributes |
|---|---|---|
| Tool call, kind server | `tools/call <tool>` | `mcp.method.name`, `gen_ai.tool.name`, `gen_ai.operation.name` = `execute_tool`, `mcp.session.id` (the reference, not the ID), `mcp.protocol.version` (over HTTP), `network.transport` (`pipe` or `tcp`), `error.type`, `rpc.status_code` (a call to an unregistered tool); `mux.connection.name`, `mux.connection.type`, `mux.tool.access`, `mux.outcome`, `mux.refusal.reason`, `mux.client.name`, `mux.client.version`, `mux.result.size`, `mux.result.truncated` |
| HTTP request, kind client | `<METHOD>` | `http.request.method`, `server.address`, `server.port`, `url.full` (redacted as above), `http.response.status_code`, `http.response.body.size`, `error.type` |
| Upstream MCP call, kind client | `tools/call <tool>` | `mcp.method.name`, `gen_ai.tool.name`, `server.address`, `server.port`, `error.type` |
| SQL statement, kind client | `<OPERATION> <database>` | `db.system.name`, `db.namespace`, `db.operation.name`, `db.query.text` (literals replaced), `db.response.returned_rows`, `mux.db.affected_rows`, `server.address`, `server.port`, `error.type` |
| SSH operation, kind client | `ssh <tool>` | `network.protocol.name` = `ssh`, `server.address`, `server.port`, `mux.ssh.user`, `process.exit.code`, `mux.ssh.stderr_bytes`, `mux.refusal.reason`, `error.type` |
| Mail session, kind client | `imap`, `smtp` | `network.protocol.name`, `server.address`, `server.port`, `error.type` |

All of them carry `mux.operation.kind` except the tool call; SQL, SSH and mail operations carry `mux.operation.bytes` where they transferred something. Events: `mux.file.write` (`file.size`), `mux.refusal` (`mux.refusal.reason`), `mux.note`. An exported log record carries its component as `mux.component`.

A span whose operation failed has the status `Error`; for HTTP that includes every 4xx and 5xx answer. `error.type` is the HTTP status code as text, `timeout`, `canceled`, the Go type of the error, or `tool_error` for a tool that answered with an error result. A refused call is an error result to the agent and is exported as one — status `Error`, `error.type` = `tool_error` — with `mux.outcome` = `refused`, so a backend can tell refusals from failures. A call to an unregistered tool is an invalid request; its span has an unset status and `rpc.status_code` = `-32602`. Its `gen_ai.tool.name` is `(unregistered)`: the name is whatever the client sent, and that stays in the journal.

The conventions for HTTP, databases, network and `error.type` are stable, with the exception of the opt-in attributes `http.response.body.size`, `db.response.returned_rows` and `process.exit.code`. Those for MCP and tool calls (`mcp.*`, `gen_ai.*`) are marked *Development* by OpenTelemetry and may be renamed; mux follows `semantic-conventions-genai` v0.1.0, and the names are in one file, `internal/telemetry/attrs.go`. The journal has its own field names and its own version and does not change with them; the tables on this page are the mapping.

### Trace context

A client that sends W3C trace context gets its trace continued. mux looks in the `_meta` of the request first — `traceparent` and `tracestate`, the keys the MCP specification reserves — and then in the HTTP headers of the request, where some clients put it; when both are there, `_meta` names the parent and the header context becomes a link. Of the context, mux takes the IDs and the sampling flag. `tracestate` and `baggage` are the client's own data: they are neither kept nor passed on.

The client's sampling decision governs export, not the journal: a call whose trace the client marked as unsampled is recorded locally like any other, and neither its spans nor the log records written under it are exported. `OTEL_TRACES_SAMPLER` has no effect.

Outbound, mux passes trace context to upstream MCP servers, in `_meta`, when it exports the span itself — a parent that exists nowhere would break the upstream's trace rather than extend it. It adds no trace headers to requests to HTTP APIs: those services take no part in the trace.

### Export

Export is off until mux is told where to export to:

```toml
[telemetry]
endpoint = "https://collector.example.com:4318"   # base URL of an OTLP/HTTP collector
# traces = true     # tool calls and their operations
# logs = true       # the diagnostic log, INFO and above
# content = false   # see "What leaves the machine"
```

or `MUX_TELEMETRY_ENDPOINT`, which wins over the file like the other `MUX_` variables. mux appends `/v1/traces` and `/v1/logs` to the endpoint; `http://` is fine for a collector on the same host or network.

mux does not start exporting because `OTEL_EXPORTER_OTLP_ENDPOINT` is set. A stdio instance inherits the environment of the agent that starts it, and telemetry configured for the agent is not a decision about mux. To take the endpoint from the standard variables, say so: `endpoint = "env"` (or `MUX_TELEMETRY_ENDPOINT=env`); the per-signal variables (`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, `…_LOGS_ENDPOINT`) count only then — an endpoint given to mux is the endpoint for both signals. The variables for timeout, compression and certificates are honoured either way, as the OpenTelemetry SDK documents them; so are `OTEL_SERVICE_NAME` and `OTEL_RESOURCE_ATTRIBUTES`. `OTEL_SDK_DISABLED=true` switches export off whatever else is set; the journal is not affected.

Headers that carry a credential belong in the secret store: `secret_set` with the key `telemetry-headers`, in the format of `OTEL_EXPORTER_OTLP_HEADERS` (`name=value,name=value`, values URL-encoded). They are read when the instance starts; if the vault is still locked then, export runs without them. With an endpoint given to mux, these are the headers, or there are none: `OTEL_EXPORTER_OTLP_HEADERS` in the environment of a stdio instance is the credential of the agent's telemetry and is not sent to mux's collector. With `endpoint = "env"` the variable counts, unless the secret store has headers.

The transport is OTLP over HTTP with protobuf. `OTEL_EXPORTER_OTLP_PROTOCOL=http/json` switches traces to JSON; `grpc` is not supported — mux logs why and does not export.

Exported records carry the resource attributes `service.name` (`mux`), `service.version`, `service.instance.id` (random per process), `process.pid`, `host.name`, and `mux.installation.id` (the instance ID that provisioning uses).

Export stays out of the way: records are queued and sent in the background. While the collector cannot be reached, the log says so once every ten minutes, with the number of failed attempts; records that no longer fit the queue are dropped. When an instance stops, it gets a moment to send what is queued — two seconds for a stdio instance, five otherwise — after the journal is complete. The commands that only read (`mux activity`, `mux logs`) export nothing.

### What leaves the machine

Exported by default:

- for every call: the tool name (`(unregistered)` for a tool mux does not have), connection name and type, access class, client name and version, the reference to the session, the transport, outcome, refusal code, `error.type` (a status code, `timeout`, `canceled`, or the Go type of the error), sizes and durations;
- for every operation: host and port, the redacted URL (which includes the path), the statement with literals replaced, the database name, the SSH user, status and exit codes, sizes — that of a file written among them;
- for the log: the records of level `INFO` and above, with their message and component; of their attributes the numbers and booleans, and those texts that are names from mux's own configuration or values from a fixed set — `connection(s)`, `type`, `tool(s)`, `tunnel(s)`, `client`, `outcome`, `refusal`, `store`, `key(s)` (the name of a secret), `mode`, `version`, `method`, `status`, `state`, `provider`, `channel`, `notifier`, `section`, `action`, `level`, `format`, `signal`;
- the host name of the machine, the process ID and the installation ID (see the resource attributes above).

Exported only with `content = true`:

- the argument summary (as `mux.tool.arguments` — what `[activity] arguments` keeps, so with `full` the arguments themselves), SSH command lines, error texts, the wording of refusals and notes, the paths of files written;
- every other attribute of a log record — a command line, a path, an error text, an address — with credentials inside it replaced on the way out, and the lines a dependency writes through Go's standard logger.

Not exported at any setting: `DEBUG` records; what the `telemetry` component itself logs — a collector that is down would be told so through the collector; anything written under a call its client marked as unsampled.

Not exported because not recorded: the values of query parameters, request and response bodies, results.

What goes out is two lists of names in `internal/telemetry/export.go`, one for spans and one for the log. An attribute that is not on them stays on the machine.

## Configuration

```toml
[log]
level = "info"            # debug, info, warn, error
stderr_format = "text"    # text or json; the files are always JSON Lines
max_size = "10MB"         # per file: mux.log and activity.jsonl
max_files = 4             # rotated generations kept per file

[log.levels]              # a level of its own for single components
# wireguard = "debug"

[activity]
arguments = "names"       # names, summary or full
log = true                # one line per tool call in the diagnostic log

[telemetry]
endpoint = ""             # OTLP/HTTP base URL, or "env"; empty = no export
traces = true
logs = true
content = false
```

`MUX_LOG_LEVEL` and `MUX_LOG_FORMAT` (the stderr format) override `level` and `stderr_format`. Both also apply before the configuration file is read, which makes `MUX_LOG_LEVEL` the way to debug a start that fails early.

Everything here is read when an instance starts. An invalid value is named in the log and replaced by the default; it never stops the start. `max_files = 0` is the default like no value at all. A component in `[log.levels]` that nothing logs under is accepted: components are not a fixed list. The limits of the files apply from then on: the records an instance writes before it has read its configuration never rotate a file.

The journal has no off switch. `arguments = "names"`, the default, is the least it records: that a tool was called, on which connection, by which client, with which outcome and through which operations on which targets — and nothing of what was said.

## What is recorded, and what is not

On the machine that runs mux, always:

- every tool call: name, connection, client, duration, outcome;
- the names of its arguments;
- its operations, by what they were done to and how they ended: method and host of a request, the first word and the database of a statement, the host of an SSH command with its exit code, the path of a file written, sizes;
- changes to configuration and secrets, by name.

With `arguments = "summary"`, in addition:

- of the arguments a summary that leaves out secrets and long texts;
- of the operations what was said: the redacted URL of a request, a statement with its literals replaced, an SSH command line with credentials replaced;
- the headline of the error text of a failed call or operation, redacted and cut.

Never, at any setting: the value of an argument or a variable whose name says it is a secret, or that a tool declares as one; the values of URL query parameters; request and response bodies as they go over the wire; results of tools; the content of files and mails read.

One thing is recorded with `summary` that mux did not write: the error text. It comes from a remote system or a library, and a server that answers "invalid recipient jane@example.com" has put a few words of the request into it. mux keeps its headline, at most 300 bytes, with credentials replaced — and treats it as content: it is not exported unless content is.

Depending on the setting: what an agent *passed* — with `full`, a mail body or a SQL literal that was an argument is in the journal.

The limits of the redaction are those of pattern matching: it is a net, not a proof. A password on a command line in a form the patterns do not know, a credential in an error text a remote system made up, a secret in a short argument with an unsuspicious name: with `summary` or `full` these can reach the journal. The journal then deserves the care of a shell history — it is as sensitive, for the same reason. It is included in whatever backs up the home directory. To clear it, delete `activity.jsonl` and its generations (`activity.jsonl.1` …) in the log directory. A running instance notices at its next record and starts a new file; the `.lock` file may go with the rest, the instances make it anew.

When the disk fills up, the files stop growing and nothing else stops: calls are served, their records stay in the memory of their instance — where the desktop app shows them —, and the log says so once a minute. The files take at most `max_size` times `max_files` plus one each; lowering either takes effect at the next rotation, which also removes the generations beyond the new limit.

## Upgrading from a version before 0.59

- `mux.log` changes from text to JSON Lines. A text log found at the first start is moved to `mux.log.legacy`, once; a legacy file that is already there is never replaced. An instance of the old version that is still running goes on writing text into `mux.log`; readers show such lines as they are.
- stderr changes its format, and lines that tools used to print — `[tool] Call: …`, `[ssh] … exec "…" exit=…`, `[output] wrote …` — are now structured records of the components `activity`, `ssh` and `output`. Anything that parses the old lines has to be adapted; `stderr_format = "json"` is the stable thing to parse.
- A stdio instance now writes `ERROR` records to stderr; before, only two fatal messages went there.
- New files in the log directory: `activity.jsonl`, `crash.log`, the rotated generations and two `.lock` files. With the defaults the directory can grow to about 100 MB, where one log of at most 10 MB was before.
- `mux <word>` is a command now: `activity`, `logs`, `git-credential`. An unknown word, and a word after the options, ends mux with exit code 2 instead of starting an instance. A client that starts mux with a stray argument (`mux stdio`) has to drop it.
- The SSH audit says less unless it is asked for more. The records of component `ssh` in the log and the answers of `GET /audit/ssh` come from the journal, and with the default `arguments = "names"` they hold which connection ran a command, on which host, how long it took and how it ended — not the command line, and not the text of an error or a refusal. An installation that relies on the command lines sets `arguments = "summary"`.
- `GET /audit/ssh` answers from the journal: it now survives restarts and reaches back further; `capacity` in its answer is the largest `limit` it accepts. Its `refused` and `error` texts are the redacted, bounded ones of the journal, and a journal that cannot be read is a `500` instead of an empty list.
- `/mcp` refuses a request whose `Origin` is not this machine, and one without an `Origin` that the browser marks as cross-site. A client that is no browser sends neither; a page served from `localhost` passes; a client that lives in a browser extension or a webview and sends its own `Origin` is refused.
- Tools refuse paths inside mux's own directories in their file arguments. For the state directory that is new; for the configuration directory it was a rule of mail attachments only and now holds for every upload and every file a tool writes. Tools also refuse to call mux's own listener.
- The `query` tools of MariaDB and PostgreSQL connections run their statement in a read-only transaction; PostgreSQL takes one statement per call. A statement that got through because it began with `SELECT` or `WITH` and changed data all the same is refused now, by the database and with its error. That includes `SELECT … FOR UPDATE`, `nextval()`, a function that writes and, on MariaDB, `EXPLAIN` of a write; on a MariaDB connection that may write, `execute` now runs these and returns their rows. On MariaDB a `query` whose text holds the word `OUTFILE` or `DUMPFILE` is refused. A server that knows no read-only transactions (MySQL before 5.6, MariaDB before 10.0) or a pgbouncer in statement mode cannot serve `query` any more. Because PostgreSQL prepares the statement, one with a placeholder (`EXPLAIN (GENERIC_PLAN) … WHERE v = $1`) fails for want of its argument. On MariaDB, `query` refuses to run while a transaction begun through `execute` is open on the connection. On ClickHouse, a `query` that begins with `WITH` and holds the word `INSERT` is refused.
- The database name of a MariaDB or PostgreSQL connection is a name and nothing else: driver options appended to it (`shop?allowAllFiles=true`) are no longer passed on. An IPv6 host may be written with or without brackets, for all three database types.
- The error texts of two tools changed their shape, so that the message stands on its first line: Gemini (`Gemini API error (HTTP 400)`, the body below it) and the Supabase logs (`SQL was: …` on a line of its own).
- What tools tell the client about themselves (`readOnlyHint`) is set for every tool. A client that asks before running a tool that is not read-only will ask less often: the tools that only read say so now. Six tools that read and can write their result to a path went the other way, from `true` to `false`, and such a client starts asking for them: `api_get` of bunq and Hetzner Cloud, `get_attachment` of Nylas and YouTrack, `function_get` of Supabase, `admin_get` of YouTrack.
- An unreadable `@revoked` line in a `known_hosts` file refuses the file — at the start, and at any handshake after an edit that left one. Host keys of type `ssh-dss` are no longer supported by the SSH library mux builds on; a `@revoked` line for such a key is skipped.
- The binary is about 5 MB larger, and building mux needs Go 1.26.

## Rules for code

These hold for every change to mux.

1. **Log through `log/slog`, with the logger of the component**: `var logger = logging.For("<component>")` at package level; in `internal/tools`, one per connection type (`imapLog`, `bunqLog`). Never the standard `log` package, never `fmt.Fprintf(os.Stderr, …)` for a diagnostic. What a command prints for its user — `mux logs`, the usage text — is output, not logging.
2. **The message is a constant; everything that varies is an attribute.** `logger.Info("tunnel started", "tunnel", name)`. Lowercase, no period, no component name, no formatted values. Attribute keys in `lower_snake_case`, from the [list above](#attributes) where one fits.
3. **An error is logged as `logging.Err(err)`**, which redacts its text. Text from outside mux's own code that goes into any other attribute — a URL, a command line, what a server answered — passes `internal/redact` first.
4. **Choose the level by the table above.** A line that would print for every tool call is `DEBUG`.
5. **Where there is a `ctx` of a tool call, use it**: `logger.WarnContext(ctx, …)` ties the record to the call.
6. **A handler does not log that it was called, how long it took or whether it failed.** The middleware records every call the same way.
7. **Every tool declares its access** (`ToolDef.Access`) — `write` for whatever outlasts the call, see [Access](#access) — and the arguments that are secrets under a name the recorder would not recognize (`ToolDef.Secret`). An argument that makes the tool write a file here is called `output_file` or `output_dir`: the recorder and the tool's `readOnlyHint` go by these names.
8. **Everything a tool does to the outside goes through an instrumented path**: an HTTP client built on `telemetry.Transport`; a statement inside `telemetry.StartDB`; a mail session inside `telemetry.StartMail`; an ssh operation through `recordSSH`. A connection type that speaks something else adds its own kind of operation — in `internal/telemetry` and `internal/activity`, on this page, and in what the command line and the desktop app render.
9. **A file written on the machine running mux is recorded**: `recordFileWritten(ctx, path, size)`.
10. **A guard that stops a call says so**: `return telemetry.Refuse(ctx, telemetry.RefusedReadOnly, message), nil`. A guard is a rule of the connection — read-only, an allow or deny list, a protected field, a path. Invalid arguments and a remote system that says no are errors, not refusals.
11. **A result that mux cuts is marked**: `telemetry.Truncated(ctx, "response body at 512 KB")`.
12. **Handlers do not touch spans.** They call the helpers above, so how a fact is emitted can change in one place.
13. **No secret and no long text goes into a log record** — not as an attribute, not in a message. The record of a call keeps the first line of the error returned to the agent. So the first line says what went wrong, and what the far side sent — a body, an output — goes on the lines below.

Tests can read what a call recorded: `telemetry.StartTest(t.TempDir())` returns the journal, `telemetry.CallTool` runs a handler the way the server does, `logging.Capture()` returns a function that returns the log records written since, and one that ends the capture.
