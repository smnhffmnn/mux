# Connection Types

Every connection in mux is defined as a `[[connections]]` entry in `config.toml`. Each connection's MCP tools are prefixed with the connection name: a connection named `mydb` exposes tools like `mydb_query`, `mydb_list_tables`, etc.

## Database Connections

### MariaDB

Connects to a MariaDB/MySQL server via the Go `mysql` driver.

**Required fields**: `name`, `type`, `host`, `user`

**Optional fields**: `port` (default: 3306), `database`, `read_only` (default: false), `tunnel`, `instructions`

**Secret**: `{name}-password` in secret store

```toml
[[connections]]
name = "local-dev"
type = "mariadb"
host = "localhost"
port = 3306
user = "root"
database = "myapp"
read_only = false
```

**MCP tools exposed**:

| Tool | Description |
|------|-------------|
| `{name}_query` | Execute a read-only SQL query (SELECT, SHOW, DESCRIBE, EXPLAIN, WITH), one statement per call, in a read-only transaction. Returns JSON. A text that names `OUTFILE` or `DUMPFILE` is refused. |
| `{name}_execute` | Execute a write SQL statement (INSERT, UPDATE, DELETE). Returns affected rows. Also runs what `query` cannot because it writes or locks (`SELECT … FOR UPDATE`, a sequence, `EXPLAIN` of a write) and returns its rows. Blocked when `read_only = true`. |
| `{name}_list_tables` | List all tables in the configured database. |
| `{name}_describe_table` | Show column schema (name, type, nullability, keys, defaults). Parameter: `table` (required). |

### PostgreSQL

Connects to a PostgreSQL server via `lib/pq`.

**Required fields**: `name`, `type`, `host`, `user`

**Optional fields**: `port` (default: 5432), `database`, `tunnel`, `instructions`

**Secret**: `{name}-password` in secret store

```toml
[[connections]]
name = "production"
type = "postgresql"
host = "10.100.0.5"
port = 5432
user = "readonly"
database = "production"
tunnel = "office-vpn"
instructions = "Production database."
```

**MCP tools exposed**:

| Tool | Description |
|------|-------------|
| `{name}_query` | Execute a read-only SQL query (SELECT, SHOW, EXPLAIN, WITH), one statement per call, in a read-only transaction. Returns JSON. |
| `{name}_list_tables` | List all tables (excludes `pg_catalog` and `information_schema`). Returns `schema.table` format. |
| `{name}_describe_table` | Show column schema. Parameter: `table` (required, supports `schema.table` notation, defaults to `public` schema). |

### ClickHouse

Connects to a ClickHouse server via `clickhouse-go`. Protocol is auto-detected from port: 8123/8443 = HTTP, anything else = native TCP.

**Required fields**: `name`, `type`, `host`, `user`

**Optional fields**: `port` (default: 8123), `database` (default: `"default"`), `secure` (TLS for HTTP, default: false), `tunnel`, `instructions`

**Secret**: `{name}-password` in secret store

```toml
[[connections]]
name = "analytics"
type = "clickhouse"
host = "10.100.0.10"
port = 8123
user = "analyst"
database = "analytics"
secure = false
tunnel = "office-vpn"
```

**MCP tools exposed**:

| Tool | Description |
|------|-------------|
| `{name}_query` | Execute a read-only SQL query. Use fully qualified names (`database.table`) to query across databases. A statement that begins with `WITH` and names `INSERT` is refused. |
| `{name}_list_databases` | List all databases with engine and comment. |
| `{name}_list_tables` | List tables. Optional parameter: `database` (omit to list all non-system databases). |
| `{name}_describe_table` | Show column schema with types, defaults, and comments. Parameter: `table` (required, supports `database.table` notation). |

## API Connections

### Reading and writing on a database connection

The `query` tool of a MariaDB, PostgreSQL or ClickHouse connection is for statements that read: mux checks that the statement begins like one that reads, and leaves the rest to the database, which knows its own syntax: on PostgreSQL the statement is prepared inside a read-only transaction — the server takes one statement that way, and refuses what would change data; on MariaDB it runs in a read-only transaction, over a connection that takes one statement per call. `WITH … DELETE` begins like a read and is refused there. One thing a read-only transaction does not stop is a file written on the database server, so on MariaDB a text that holds the word `OUTFILE` or `DUMPFILE` anywhere is refused — an alias of that name with it. ClickHouse has no read-only transaction: there the first word is the check, the server runs one statement per query, and a text that begins with `WITH` and holds the word `INSERT` is refused, because ClickHouse takes a `WITH` clause in front of an `INSERT`. An account that can only read (`readonly = 1` in its profile) is the firmer ground there. What the database refuses comes back as its error: `SELECT … FOR UPDATE`, a sequence, a function that writes and, on MariaDB, `EXPLAIN` of a write. On a MariaDB connection that may write, `execute` runs these and returns their rows — as it does for a write with `RETURNING` and for the statements that look after a table (`CHECK`, `ANALYZE`, `CHECKSUM`, `OPTIMIZE`, `REPAIR`); a procedure (`CALL`) answers with a count, as before. Beginning a transaction commits one that is open: where an agent has begun one through `execute`, `query` says so and runs nothing, so that a `SELECT` does not commit what a `ROLLBACK` was meant to undo.

### Microsoft Graph

Accesses Microsoft 365 mail, calendar, and SharePoint via the Microsoft Graph REST API. Authentication uses the OAuth 2.0 device code flow -- no client secret needed, just sign in with your browser when prompted.

**Required fields**: `name`, `type`

**Optional fields**: `scopes` (override default scopes), `tunnel`, `instructions`

**Secret**: `{name}-oauth-refresh-token` in secret store (stored automatically after first login)

Default scopes: `User.Read Mail.Read Mail.ReadWrite Mail.Send Calendars.ReadWrite Calendars.Read.Shared offline_access`

```toml
[[connections]]
name = "outlook"
type = "microsoft-graph"
```

**MCP tools exposed**:

| Tool | Description |
|------|-------------|
| `{name}_auth_status` | Check authentication status. |
| `{name}_auth_login` | Start device code flow. Returns a `user_code` and verification URL. |
| `{name}_auth_poll` | Poll for device code completion. Parameter: `device_code` (required). |
| `{name}_list_conversations` | List conversations grouped by thread. Reads a window of the newest messages (`limit`×3, at most 250) — page backwards with `offset` (messages to skip: 250, 500, …) until the folder's `totalItemCount` from `list_mail_folders` is reached. Parameters: `limit` (default: 20), `offset` (default: 0), `folder_id` (default: Inbox). |
| `{name}_get_conversation` | Get all messages in a conversation, with full body. Scans recent messages across all folders by default; pass `folder_id` to scope to one folder. For a specific older/archived message, use `get_message`. Parameters: `conversation_id` (required), `folder_id` (optional). |
| `{name}_get_message` | Get a single message by ID with full body, regardless of folder (incl. archived). Use to fetch the full body of a message found via `search_messages` (which returns only `bodyPreview`). Parameter: `message_id` (required). |
| `{name}_archive_conversation` | Move all inbox messages of a conversation to Archive. Parameter: `conversation_id` (required). |
| `{name}_delete_conversation` | Delete all inbox messages of a conversation. Parameter: `conversation_id` (required). |
| `{name}_search_messages` | Search messages across all mail folders using KQL. Parameters: `query` (required), `limit` (optional). |
| `{name}_create_reply_draft` | Create a reply draft (does NOT send). Parameters: `conversation_id`, `body` (required), `attachments` (optional, see below). |
| `{name}_create_draft` | Create a new email draft from scratch (does NOT send). Parameters: `to`, `subject`, `body` (required), `cc`, `bcc`, `attachments` (optional). |
| `{name}_create_forward_draft` | Create a forward draft (does NOT send). Parameters: `conversation_id`, `to` (required), `body`, `cc`, `bcc`, `attachments` (optional). |
| `{name}_send_draft` | Send an existing draft (created by `create_draft` / `create_reply_draft` / `create_forward_draft`). Dispatches immediately and moves it to Sent Items. Parameter: `draft_id` (required). |
| `{name}_list_attachments` | List attachments of a message. Parameter: `message_id` (required). |
| `{name}_get_attachment` | Get attachment content. A file attachment comes back as JSON with the bytes stored as a [blob](blobs.md) (`blob`, `blobUrl`, `blobRef`); images ≤ 5 MB also as image content; item and reference attachments return their JSON as is. With `output_file` the file is written to that absolute path on the machine running mux instead (must not exist; the answer carries `path` and `bytesWritten`), or stored as a blob with `"blob"` — only for file attachments; for an item or reference attachment `output_file` is an error. The content is fetched raw (`/$value`) and streamed: a path takes an attachment of any size the mailbox delivers, a blob one up to the store's per-blob cap (`max_blob`, 256 MiB by default); a download that delivers nothing for a minute is given up, and a file at a path is complete only once the call has returned. A stdio instance without a blob store returns the bytes as base64 unless `output_file` names a path ([sandboxed clients](blobs.md#sandboxed-clients)) — up to 6 MiB, a larger attachment needs `output_file` with a path there. Parameters: `message_id`, `attachment_id` (required), `output_file`. |
| `{name}_sp_list_sites` | Search SharePoint sites. Parameter: `query` (default: `*`). |
| `{name}_sp_get_site` | Get SharePoint site details. Parameter: `site_id` (required). |
| `{name}_sp_list_drives` | List document libraries for a site with quota info. Parameter: `site_id` (required). |
| `{name}_sp_list_items` | List files/folders in a drive. Parameters: `drive_id` (required), `item_id`, `order_by`, `top`, `page_token`. |
| `{name}_sp_get_item_versions` | Get file version history. Parameters: `drive_id`, `item_id` (required). |
| `{name}_sp_storage_report` | SharePoint storage usage report (admin only). Parameter: `period` (D7/D30/D90/D180). |
| `{name}_sp_search` | Search files/folders in a drive. Parameters: `drive_id`, `query` (required), `top`. |
| `{name}_cal_calendar_view` | List events in a time range. Recurring series are expanded into individual occurrences. Parameters: `start`, `end` (required), `top` (optional). |
| `{name}_cal_get_event` | Get a single event by ID, including body, attendees, and online meeting info. Parameter: `event_id` (required). |
| `{name}_cal_create_event` | Create a calendar event. Parameters: `subject`, `start`, `end` (required), plus `time_zone`, `body`, `location`, `attendees`, `online_meeting`, `all_day` (optional). |
| `{name}_cal_update_event` | Update fields on an existing event. Parameter: `event_id` (required), plus any of `subject`, `start`, `end`, `time_zone`, `body`, `location`, `attendees`. |
| `{name}_cal_delete_event` | Delete an event. Parameter: `event_id` (required). For meetings the user organized, this cancels and notifies attendees. |
| `{name}_cal_get_schedule` | Get free/busy availability for one or more mailboxes. Parameters: `schedules`, `start`, `end` (required), `time_zone`, `interval` (optional, 5–1440 minutes). |

**Attachments on drafts.** The three draft tools take `attachments`: a list of files, each a [blob](blobs.md) the agent uploaded to mux (`blob:<id>`, named on upload with `X-Blob-Name` or `?name=`) or an absolute path where agent and mux share a disk — any file mux may read, except those in its own configuration and state directories (its `output` directory excepted from that). An entry may be an object `{"file": "blob:<id>", "name": "report.xlsx"}` to attach the file under another name — a blob uploaded without a name needs this; otherwise the blob's name or the path's file name is used. Names must be unique within one call (case-insensitive), and each blob or path may appear once. Graph cannot create a message with files in one request, so the draft is created first and every file becomes one attachment on it: under 3 MB as a `fileAttachment` with the bytes in the request, from 3 MB through an upload session (ranges of 3.75 MB to the pre-authenticated URL Graph hands out), up to a 150 MB cap. Exchange's own message size limit (35 MB by default) applies when the draft is sent, not when it is built. The files are checked before the draft is created — a missing blob, an empty file, a duplicate name, a repeated file or a file over the cap leaves no draft behind. The result lists what was attached (`attachments`: id, name, size, content type, the entry it came from); a file that fails after the draft exists is named in `attachment_errors`, the draft stays with the rest, and the result is an error, so the draft is not sent as is. A throttled attachment write (429, or 503 with a Retry-After) is retried once; an ambiguous gateway error is not, to avoid a duplicate attachment. A blob is deleted once its attachment is on the draft; the blob of a failed file is kept for the retry. `send_draft` is unchanged — it sends the draft with whatever is attached to it.

### OpenAI

HTTP client for the OpenAI REST API with automatic Bearer authentication.

**Required fields**: `name`, `type`

**Optional fields**: `url` (default: `https://api.openai.com`), `instructions`

**Secret**: `{name}-token` in secret store (API key)

```toml
[[connections]]
name = "openai"
type = "openai"
```

**MCP tools exposed**:

| Tool | Description |
|------|-------------|
| `{name}_get` | HTTP GET to the OpenAI API. Params: `path` (required, e.g. `/v1/models`), `output_file` (optional: an absolute path, or `"blob"` to receive binary/large responses as a blob). |
| `{name}_request` | HTTP POST/PUT/PATCH/DELETE with a JSON body, or a multipart file upload. Params: `method`, `path`, `body` (JSON string), `output_file`, `file_path`, `file_field` (default `file`), `form_fields`. Use for `/v1/chat/completions`, `/v1/responses`, `/v1/embeddings`, `/v1/images/generations`; multipart endpoints such as `/v1/audio/transcriptions` or `/v1/files` take `file_path` plus `form_fields` (e.g. `{"model": "whisper-1"}`). See [Uploading files](#uploading-files). |

Default instructions describe both tools and list common POST endpoints.

### ElevenLabs

HTTP client for the ElevenLabs audio API with automatic `xi-api-key` authentication.

**Required fields**: `name`, `type`

**Optional fields**: `url` (default: `https://api.elevenlabs.io`), `instructions`

**Secret**: `{name}-token` in secret store (API key)

```toml
[[connections]]
name = "elevenlabs"
type = "elevenlabs"
```

**MCP tools exposed**:

| Tool | Description |
|------|-------------|
| `{name}_get` | HTTP GET request to the ElevenLabs API. Params: `path` (required, e.g. `/v1/voices`), `output_file` (optional: an absolute path, or `"blob"` to receive the body as a blob). |
| `{name}_post` | HTTP POST with a JSON body. Params: `path` (required, e.g. `/v1/text-to-speech/{voice_id}`), `body` (required, JSON string), `output_file` (optional: an absolute path, or `"blob"`). Use for text-to-speech, streaming TTS and sound generation. |

**Binary responses are never inlined.** The text-to-speech endpoints answer with raw audio bytes; without `output_file` the connector stores them as a [blob](blobs.md) and returns the reference plus metadata (status, content-type, size) — the agent fetches the audio from mux, from any machine (a stdio instance without a store writes the file to the config directory's `output/` instead, as before). With `output_file` the destination is a path on mux's disk (for the laptop, where agent and mux share it) — an unusable path (relative, or a file that already exists) is rejected *before* the request is sent, so a paid generation is not thrown away.

Whether a response counts as binary is decided by its `Content-Type`: textual types (`application/json`, `application/xml`, `text/*`, `+json`/`+xml`, and the common `application/` text formats) are returned inline as text — the first 512 KB, with a marker that names the blob holding the whole body when a 2xx is longer; everything else becomes a blob — audio types under their real extension, other binary payload as `.bin`. If the server declares no type at all, mux sniffs the first bytes, so header-less audio still becomes a blob. Non-2xx responses are always inlined, so an API error stays readable and stores nothing.

Endpoints that wrap audio in JSON (e.g. `…/with-timestamps`) count as textual — over 512 KB the result carries the first 512 KB as a preview and the blob with the whole body; pass `output_file` to skip the preview.

Default instructions describe available endpoints (TTS, streaming TTS, sound generation, voices, models, subscription) and the file handling.

### Recraft

HTTP client for the Recraft image generation API with automatic Bearer authentication. The base URL already includes `/v1`, so all paths must be specified **without** a `/v1` prefix. Note that Recraft returns WebP images by default, even when `response_format` is set to `"url"`.

**Required fields**: `name`, `type`

**Optional fields**: `url` (default: `https://external.api.recraft.ai/v1`), `instructions`

**Secret**: `{name}-token` in secret store (API key)

```toml
[[connections]]
name = "recraft"
type = "recraft"
```

**MCP tools exposed**:

| Tool | Description |
|------|-------------|
| `{name}_get` | HTTP GET request to the Recraft API. Parameter: `path` (required, e.g. `/users/me`). |
| `{name}_post` | HTTP POST with a JSON body or a multipart image upload. Parameters: `path` (required, e.g. `/images/generations`), `body` (JSON string, required unless `file_path` is given), `file_path`, `file_field` (default `file`), `form_fields`. See [Uploading files](#uploading-files). |

Default instructions describe available endpoints:

| Endpoint | Description |
|----------|-------------|
| `POST /images/generations` | Generate image from text prompt. Body: `prompt`, `model` (`recraftv4`, `recraftv4_vector`, `recraftv4_pro`, `recraftv4_pro_vector`, `recraftv3`, `recraftv3_vector`), `size`, `style`, `n`, `response_format`. V4 styles: `realistic_image`, `digital_illustration`. V3 styles: `realistic_image`, `digital_illustration`, `vector_illustration`. Sizes: 1024x1024, 1365x1024, 1024x1365, 1536x1024, 1024x1536, 1820x1024, 1024x1820, 1024x2048, 2048x1024, and more. |
| `GET /users/me` | User info and remaining credits. |
| `POST /images/vectorize` | Vectorize a raster image (multipart: file). |
| `POST /images/removeBackground` | Remove image background (multipart: file). |
| `POST /images/crispUpscale` | Crisp upscale (multipart: file). |
| `POST /images/creativeUpscale` | Creative upscale with enhancement (multipart: file). |
| `POST /images/imageToImage` | Image-to-image transformation (multipart: file, prompt, strength). |
| `POST /images/inpaint` | Inpainting (multipart: file, mask, prompt). |
| `POST /images/replaceBackground` | Replace image background (multipart: file, prompt). |
| `POST /styles` | Create a style reference (multipart: files). |

The multipart endpoints take the image via `file_path`; text values such as `prompt` or `strength` go into `form_fields`. One file per request — `/images/inpaint` (file + mask) and a multi-file `/styles` call are out of reach for now.

### Ideogram

HTTP client for the Ideogram image generation API with automatic `Api-Key` header authentication.

**Required fields**: `name`, `type`

**Optional fields**: `url` (default: `https://api.ideogram.ai`), `instructions`

**Secret**: `{name}-token` in secret store (API key)

```toml
[[connections]]
name = "ideogram"
type = "ideogram"
```

**MCP tools exposed**:

| Tool | Description |
|------|-------------|
| `{name}_get` | HTTP GET request to the Ideogram API. Parameter: `path` (required). |
| `{name}_post` | HTTP POST with a JSON body or a multipart image upload. Parameters: `path` (required, e.g. `/v1/ideogram-v3/generate`), `body` (JSON string, required unless `file_path` is given), `file_path`, `file_field` (default `image`), `form_fields`. See [Uploading files](#uploading-files). |

Default instructions describe available endpoints:

| Endpoint | Description |
|----------|-------------|
| `POST /v1/ideogram-v3/generate` | Generate image from text prompt. Body: `prompt`, `rendering_speed` (`FLASH`, `TURBO`, `DEFAULT`, `QUALITY`), `resolution`, `aspect_ratio`, `style_type` (`AUTO`, `GENERAL`, `REALISTIC`, `DESIGN`, `FICTION`), `magic_prompt`, `num_images`. |
| `POST /v1/ideogram-v3/remix` | Remix an existing image (multipart: image, prompt). |
| `POST /v1/ideogram-v3/edit` | Edit an image (multipart: image, mask, prompt). |
| `POST /v1/ideogram-v3/reframe` | Reframe/extend an image (multipart: image, resolution). |
| `POST /v1/ideogram-v3/replace-background` | Replace image background (multipart: image, prompt). |
| `POST /v1/ideogram-v3/describe` | Describe an image (multipart: image). |

The multipart endpoints take the image via `file_path` (sent as form field `image`); `prompt`, `resolution` and the like go into `form_fields`. One file per request — `/v1/ideogram-v3/edit` needs `image` and `mask` together and cannot be served yet.

### Brave Search

Web and local search via the Brave Search API. Includes client-side request counting and rate limit tracking.

**Required fields**: `name`, `type`

**Optional fields**: `url` (default: `https://api.search.brave.com`), `monthly_limit` (0 = unlimited), `instructions`

**Secret**: `{name}-token` in secret store (API key)

```toml
[[connections]]
name = "brave"
type = "brave"
monthly_limit = 2000
```

**MCP tools exposed**:

| Tool | Description |
|------|-------------|
| `{name}_web_search` | Web search. Parameters: `query` (required), `count` (default: 10, max: 20), `country`, `search_lang`, `freshness`. |
| `{name}_local_search` | Local business/place search. Parameters: `query` (required), `count` (default: 5). |
| `{name}_usage` | Show request count and rate limit stats for the current month. |

### Firecrawl

Web scraping, searching, and crawling via the Firecrawl API v2. Firecrawl
answers v1 with HTTP 410 from 2026-12-10 on; a self-hosted instance has to
serve `/v2`.

**Required fields**: `name`, `type`

**Optional fields**: `url` (default: `https://api.firecrawl.dev`), `instructions`

**Secret**: `{name}-token` in secret store (API key)

```toml
[[connections]]
name = "firecrawl"
type = "firecrawl"
```

**MCP tools exposed**:

| Tool | Description |
|------|-------------|
| `{name}_scrape` | Scrape a URL. Returns clean markdown; with any other format requested, the API's JSON response with the formats as fields of `data`. Parameters: `url` (required), `formats` (comma-separated: `markdown`, `summary`, `html`, `rawHtml`, `links`, `images`, `screenshot`, `screenshot@fullPage`; default: `markdown`), `onlyMainContent` (default: true), `maxAge` (accept a cached copy up to this many milliseconds old, at most 7 days; default: 0, always scrape afresh). |
| `{name}_search` | Web search with full page content. Results are in `data.web`. Parameters: `query` (required), `limit` (default: 5). |
| `{name}_crawl` | Start crawling from a URL. Parameters: `url` (required), `limit` (default: 10), `maxDepth` (path segments below the starting URL, 1 to 100; default: no depth limit). Returns job ID. |
| `{name}_crawl_status` | Check crawl job status and retrieve the pages. Parameter: `id` (required). |
| `{name}_map` | Discover URLs on a website. Returns links as objects with `url` and, where known, `title` and `description`. Parameter: `url` (required). |
| `{name}_usage` | Show Firecrawl credit usage for the current billing period. |

Scrape, search and crawl send `maxAge` 0: they ask Firecrawl for the page as
it is now. Left to itself, API v2 answers from its cache when it holds a copy
younger than two days; only `scrape` lets the caller opt into that. Search
does not keep to it for every result — it may still answer one from its index.

### Hyperbrowser

Stealth headless Chrome with residential proxy rotation and CAPTCHA solving via
the Hyperbrowser API. Complements Firecrawl: use it when Firecrawl fails on
Anti-Bot-protected sites (Imperva, Cloudflare, DataDome) or JS-heavy SPAs that
need a real browser.

**Required fields**: `name`, `type`

**Optional fields**: `url` (default: `https://api.hyperbrowser.ai`), `instructions`

**Secret**: `{name}-token` in secret store (API key — sent as `x-api-key` header)

```toml
[[connections]]
name = "hyperbrowser"
type = "hyperbrowser"
```

**MCP tools exposed**:

Web-scraping (stateless):

| Tool | Description |
|------|-------------|
| `{name}_scrape` | Scrape a single URL. Blocks until done (max ~90s). Params: `url` (required), `formats` (csv: markdown/html/links/screenshot), `only_main_content`, `session_options`, `proxy_country`, `session_id`. |
| `{name}_extract` | Extract structured data with AI from one or more URLs. Blocks (max ~180s). Params: `urls` (csv, required), `prompt` and/or `schema` (JSON), `system_prompt`, `session_options`, `proxy_country`, `session_id`. |
| `{name}_crawl` | Start a multi-page crawl. Async — returns `jobId`. Params: `url` (required), `max_pages` (default 10, max 100), `follow_links`, `ignore_sitemap`, `formats`, `session_options`, `proxy_country`, `session_id`. |
| `{name}_crawl_status` | Poll a crawl job and retrieve results when completed. Param: `job_id` (required). |

Session lifecycle:

| Tool | Description |
|------|-------------|
| `{name}_session_create` | Start a persistent browser session. Returns `id` + `liveUrl` (VNC). Params: `session_options`, `proxy_country`, `timeout_minutes`, `profile_id`. Sessions are billed while active. |
| `{name}_session_stop` | Stop a running session. Param: `session_id` (required). |
| `{name}_session_list` | List all active sessions. No params. |

Browser-Use agent (LLM-driven navigation, for sites where direct scrape is blocked):

| Tool | Description |
|------|-------------|
| `{name}_browser_use_agent_start` | Start an agent task. Returns `jobId` + `liveUrl`. Params: `task` (required), `llm` (default gemini-2.0-flash), `session_id`, `keep_browser_open`, `max_steps`, `session_options`, `proxy_country`. Costs ~$0.10/run + LLM tokens. |
| `{name}_browser_use_agent_status` | Poll an agent task. Returns status, steps with model decisions/actions/page-state, and `data.finalResult`. **Screenshots are stripped server-side** to keep response sizes manageable. |

`session_options` is a comma-separated list of toggles: `use_stealth`,
`use_proxy`, `solve_captchas`, `accept_cookies`. Setting `proxy_country`
implicitly enables `use_proxy`. Proxy usage and CAPTCHA solving require a paid
Hyperbrowser plan and noticeably slow down requests.

`session_id` lets stateless tools (`scrape`, `extract`, `crawl`) reuse a
session previously started with `session_create` so cookies and storage
carry forward. Note: some sites (e.g. Imperva on ImmoScout24) profile
behaviour in real time and still block direct scrapes even with a warm
session — in those cases use the Browser-Use agent.

### Google Tag Manager

Full GTM management via the Tag Manager API v2. Authentication uses a Google service account. What it may do is set by its permission on the container: *Edit* for tags, triggers and variables, *Approve* to create versions, *Publish* to publish them.

**Required fields**: `name`, `type`

**Secret**: `{name}-token` in secret store (the entire service account JSON key file content)

```toml
[[connections]]
name = "gtm"
type = "google-tagmanager"
```

**MCP tools exposed**:

| Tool | Description |
|------|-------------|
| `{name}_list_accounts` | List all GTM accounts. |
| `{name}_list_containers` | List containers. Parameter: `account_id` (required). |
| `{name}_list_workspaces` | List workspaces. Parameter: `container_path` (required). |
| `{name}_list_tags` | List tags in a workspace. Parameter: `workspace_path` (required). |
| `{name}_create_tag` | Create a tag. Parameters: `workspace_path`, `tag_body` (JSON, required). |
| `{name}_update_tag` | Update a tag. Parameters: `tag_path`, `tag_body` (JSON, required). |
| `{name}_delete_tag` | Delete a tag. Parameter: `tag_path` (required). |
| `{name}_list_triggers` | List triggers. Parameter: `workspace_path` (required). |
| `{name}_create_trigger` | Create a trigger. Parameters: `workspace_path`, `trigger_body` (JSON, required). |
| `{name}_list_variables` | List variables. Parameter: `workspace_path` (required). |
| `{name}_create_variable` | Create a variable. Parameters: `workspace_path`, `variable_body` (JSON, required). |
| `{name}_create_version` | Create a container version. Parameters: `workspace_path`, `name` (required), `notes` (optional). |
| `{name}_publish_version` | Publish a version. Parameter: `version_path` (required). |

### Asana

REST API client for Asana project management. Uses Personal Access Token authentication.

**Required fields**: `name`, `type`

**Secret**: `{name}-token` in secret store (Personal Access Token)

```toml
[[connections]]
name = "asana"
type = "asana"
```

**MCP tools exposed**:

| Tool | Description |
|------|-------------|
| `{name}_me` | Get the current authenticated Asana user. |
| `{name}_workspaces` | List all accessible Asana workspaces. |
| `{name}_projects` | List projects in a workspace. Parameters: `workspace` (required), `archived` (optional). |
| `{name}_sections` | List sections in a project. Parameter: `project` (required). |
| `{name}_tasks` | List tasks. Parameters: `project` or `section` (one required), `assignee`, `workspace`, `completed` (optional). |
| `{name}_get_task` | Get detailed information about a specific task. Parameter: `task` (required). |
| `{name}_create_task` | Create a new task. Parameters: `name` (required), `workspace`, `project`, `section`, `assignee`, `due_on`, `notes` (optional). |
| `{name}_update_task` | Update an existing task. Parameters: `task` (required), `name`, `assignee`, `due_on`, `notes`, `completed` (optional). |
| `{name}_search` | Search tasks in a workspace. Parameters: `workspace` (required), `text`, `assignee`, `completed`, `project`, `due_on_before`, `due_on_after` (optional). |

### YouTrack REST

Issues, comments, change history, attachments, agile boards and the administration API of a YouTrack instance over its REST API, shaped for a model: readable IDs, ISO 8601 timestamps in the token owner's profile time zone, custom fields as a name → value map, comments paged to completion, images as image content. Replaces the `youtrack` MCP-proxy alias for issue work and the `youtrack-agile` type for sprint queries (both keep working).

**Required fields**: `name`, `type`, `url` (the YouTrack base URL — `https://instance.youtrack.cloud` or `https://host/youtrack`; no `/api`, no `/mcp`)

**Optional fields**: `read_only` (default: false — reading tools only), `protected_fields`, `set_once_fields`, `tunnel`, `instructions`

**Secret**: `{name}-token` in secret store (Permanent Token; the tools act as that account)

Write guards are enforced in code for every client: `protected_fields` lists fields the connection never writes, `set_once_fields` fields it writes only while they are still empty. Entries read `Project:Field` or `Field` (every project).

```toml
[[connections]]
name = "youtrack-rest"
type = "youtrack-rest"
url = "https://instance.youtrack.cloud"
protected_fields = ["P:Sprint priority"]
set_once_fields = ["P:Department"]
instructions = "P = projects, T = tickets. State Review means waiting for feedback."
```

**MCP tools exposed** (reading):

| Tool | Description |
|------|-------------|
| `{name}_me` | Login, name, email and profile time zone of the account; whether the connection is read-only. |
| `{name}_search_issues` | Search with YouTrack query syntax. Parameters: `query` (required), `top` (≤ 200), `skip`, `include_description`. Compact issues with all custom fields. |
| `{name}_get_issue` | One issue in full: fields, tags, links by relation, attachments, watchers, all comments. Parameters: `issue` (required), `include_comments`, `include_description`. |
| `{name}_get_comments` | Comments with author, timestamps, visibility, attachments. Parameters: `issue` (required), `top`, `skip` (whole thread without them). |
| `{name}_get_activities` | Change history for one issue or a query. Parameters: `issue` or `query`, `categories`, `author`, `start`, `end`, `newest_first`, `top`, `skip`. |
| `{name}_get_attachment` | Attachment content: images ≤ 5 MB as image content plus a blob to pass on, small text inline, everything else as a [blob](blobs.md). Parameters: `issue`, `attachment` (id or name), `output_file` (a path on mux's disk instead). |
| `{name}_list_projects` | Projects with id, short name, name, leader. Parameter: `include_archived`. |
| `{name}_get_project` | A project with its fields: type, required, allowed values (resolved states separately). Parameter: `project`. |
| `{name}_find_users` | Users by login, name or email fragment. Parameters: `query` (required), `top`. |
| `{name}_list_link_types` | Link types and the relation phrases `link_issues` accepts. |
| `{name}_list_boards` | Agile boards with projects and current sprint. |
| `{name}_get_current_sprint` | Current sprint of a board (ISO dates). Parameter: `board` (id or name). |
| `{name}_list_sprints` | Sprints of a board, newest first. Parameters: `board`, `top`. |

**MCP tools exposed** (when `read_only = false`):

| Tool | Description |
|------|-------------|
| `{name}_create_issue` | Parameters: `project`, `summary` (required), `description`, `fields` (name → value). |
| `{name}_update_issue` | Parameters: `issue` (required), `summary`, `description`, `fields` (name → value; `null` clears). |
| `{name}_add_comment` | Parameters: `issue`, `text` (required), `visibility_groups`, `visibility_users`. |
| `{name}_update_comment` | Edit a comment's text and/or visibility. Parameters: `issue`, `comment` (required), `text`, `visibility_groups`, `visibility_users` (at least one; a list left out keeps its entries, both lists empty lift the restriction). |
| `{name}_delete_comment` | Delete a comment; the result re-reads it and reports `deleted = true` once YouTrack no longer returns it. Parameters: `issue`, `comment` (required). |
| `{name}_attach` | Upload files, several per call: `blob:<id>` entries of blobs uploaded with a name, or local paths where agent and mux share a disk. Parameters: `issue`, `file_paths` (required). Returns the full attachment list; blobs are deleted once the upload succeeded. |
| `{name}_watch` | Add watchers. Parameters: `issue`, `users` (required). |
| `{name}_link_issues` | Parameters: `issue`, `relation` (phrase as seen from issue, e.g. `parent for`), `target` (required). |
| `{name}_log_work` | Parameters: `issue`, `duration` (`90` or `1h 30m`; required), `date` (YYYY-MM-DD), `text`, `type`. |
| `{name}_run_command` | YouTrack command on one or more issues, the universal write path. Parameters: `issues`, `command` (required), `comment`, `silent`, `dry_run`. YouTrack parses the command first (`/commands/assist`); a command it does not understand, or one whose parsed form touches a guarded field — also as a bare value, an alias, or under the localized field name of a non-English instance — is refused. |
| `{name}_admin_get` | Raw GET on `/api/admin/…` or `/hub/api/rest/…`. Parameters: `path` (required), `output_file`. Paths are normalized before the prefix check; the issue subtree `/api/admin/projects/{id}/issues` is refused. |
| `{name}_admin_request` | Raw POST/PUT/PATCH/DELETE on `/api/admin/…` or `/hub/api/rest/…`. Parameters: `method`, `path` (required), `body`. Same path rules as `admin_get`, so the field guards cannot be bypassed through the administration API. |

Field values: strings for enum/state/version/build/owned/group values and user logins, arrays for multi-value fields, `YYYY-MM-DD` for date fields (stored as YouTrack does, 12:00 UTC), RFC 3339 or `YYYY-MM-DD HH:MM` in the profile time zone for date-and-time fields, numbers for integer/float, minutes or `1h 30m` for period fields, `null` to clear a field. Work item dates and sprint bounds are rendered in UTC, the zone YouTrack stores them in.

The endpoints and `fields=` selectors the type sends are listed in a registry and checked against YouTrack's published OpenAPI document (`/api/openapi.json`) by the test suite — vendored snapshot in `internal/tools/testdata/`, refreshed with `scripts/youtrack-openapi-snapshot.sh`; the `YouTrack API drift` workflow repeats the check weekly against the live document.

### IMAP

Connects to an IMAP mailbox with conversation threading (subject-based grouping): reading and searching in every folder, attachments, filing mail (archive, delete, move), managing folders, and drafts of new messages, replies and forwards with attachments. With an SMTP server configured and sending allowed, the same connection also sends mail.

**Required fields**: `name`, `type`, `host`, `user`

**Optional fields**: `port` (default: 993), `from_name`, `smtp_host`, `smtp_port` (default: 587), `allow_send` (default: false), `smtp_saves_sent` (default: false), `tunnel`, `instructions`

**Secret**: `{name}-password` in secret store — used for IMAP and SMTP

```toml
[[connections]]
name = "mail"
type = "imap"
host = "imap.example.com"
port = 993
user = "user@example.com"
from_name = "Jane Doe"
smtp_host = "smtp.example.com"
allow_send = true
```

**MCP tools exposed**:

| Tool | Description |
|------|-------------|
| `{name}_list_conversations` | List the conversations of a folder, grouped by thread. Reads a window of the newest 200 messages — page backwards with `offset` (messages to skip: 200, 400, …) until the count from `list_mailboxes` is reached. Returns latest message, participants, and message count. Parameters: `limit`, `offset`, `folder` (all optional). |
| `{name}_get_conversation` | Get all messages of a conversation in one folder with full body text, each with its `uid`, its `attachments` (`id`, `filename`, `contentType`, `size`, `isInline`) and — where it differs from the sender — its `replyTo`. A message whose text is missing or incomplete — a part the server would not deliver, more text parts than are read — says so in `contentError`. Parameters: `conversation_id` (required), `folder`. |
| `{name}_search_messages` | Search the messages of a folder by text, grouped by conversation. Parameters: `query` (required), `limit`, `folder`. |
| `{name}_list_mailboxes` | List all folders with `messages` and `unseen` counts (`statusError` where the server would not count), their hierarchy `delimiter` and the `attributes` the server gives them. |
| `{name}_list_attachments` | List the attachments of a message — the list `get_conversation` shows per message. Parameters: `uid` (required), `folder`. |
| `{name}_get_attachment` | Get the content of an attachment: as a blob (`blob`, `blobUrl`, `blobRef`; images up to 5 MB also as image content), or written to `output_file` — an absolute path on the machine running mux, or `"blob"`. A stdio instance without a blob store returns `contentBytes` (base64) up to 6 MiB. The result's `size` is the file's, and `message` names the mail it was taken from (`folder`, `uid`, `subject`, `sender`, `date`). Parameters: `uid`, `attachment_id` (required), `folder`, `output_file`. |
| `{name}_archive_conversation` | Archive a conversation: move it to the Archive folder — on Gmail to All Mail; the result names the folder. Never to Trash: an account without an Archive folder gets an error that names `create_folder`. Parameters: `conversation_id` (required), `folder`. |
| `{name}_delete_conversation` | Delete a conversation: move it to Trash (not permanent). Parameters: `conversation_id` (required), `folder`. |
| `{name}_move_conversation` | Move a conversation from one folder to another — to file it, or to bring it back from Trash or Archive. Into the Drafts folder only drafts are moved. Parameters: `conversation_id`, `folder` (the target; both required), `source_folder` (default: the inbox), `create` (create the target when it is missing; default false). |
| `{name}_create_folder` | Create a folder and subscribe to it. A folder that exists already is reported (`created: false`), not an error. Parameter: `name` (required; the full name, a subfolder written with the account's hierarchy delimiter). |
| `{name}_delete_folder` | Delete an empty folder. Refused: a folder that holds messages or subfolders, the inbox, and the folders with a role. Parameter: `name` (required). |
| `{name}_create_draft` | Create a draft of a new message — one that answers no other. Saved to Drafts, does NOT send. Returns `draft_id`. Parameters: `to`, `subject`, `body` (required), `cc`, `bcc`, `attachments`. |
| `{name}_create_reply_draft` | Create a reply draft to a message of the conversation (default: the latest). Saved to Drafts, does NOT send. The reply goes to the message's `Reply-To` (its sender when it has none). Returns `draft_id`. Parameters: `conversation_id`, `body` (required), `uid` (the message to answer), `reply_all` (also everyone else on To and Cc), `folder`, `attachments`. |
| `{name}_create_forward_draft` | Create a forward draft of a message of the conversation (default: the latest). Saved to Drafts, does NOT send. The message's text is quoted and its attachments are attached again. Returns `draft_id`. Parameters: `conversation_id`, `to` (required, comma-separated for several), `uid`, `body` (a comment above the quoted message), `cc`, `bcc`, `include_attachments` (default true), `as_attachment` (attach the original as an `.eml` file instead of quoting it; default false), `folder`, `attachments`. |
| `{name}_send_draft` | *Only with `allow_send`.* Send a draft over SMTP. Recipients are the draft's To, Cc and Bcc; Bcc is not transmitted. Only a message flagged `\Draft` is sent. The draft is removed, a copy stored in Sent. Parameter: `draft_id` (required). |
| `{name}_send_message` | *Only with `allow_send`.* Write a new message and send it in one step — no draft. Parameters as `create_draft`. |
| `{name}_reply_send` | *Only with `allow_send`.* Reply and send in one step — no draft. Parameters as `create_reply_draft`, but `uid` is required. |
| `{name}_forward_send` | *Only with `allow_send`.* Forward and send in one step — no draft. Parameters as `create_forward_draft`, but `uid` is required. |

**Folders.** Every tool works in the inbox unless `folder` names another folder — by the name `list_mailboxes` shows, found also when only its case differs (two folders that differ in nothing else have to be written exactly). Conversations are grouped by subject, so a conversation has the same ID in every folder; `get_conversation` shows the part of it that lies in the folder asked for. A `uid`, on the other hand, belongs to the folder it was read in: the tools that take one take the same `folder` with it, and the same number names another message elsewhere. `move_conversation` takes the target as `folder` and the place the conversation lies in as `source_folder`, like the `nylas` type.

mux finds the folders with a role — Drafts, Sent, Trash, Archive — by their special-use attribute (`\Drafts`, `\Sent`, `\Trash`, `\Archive`, RFC 6154), as far as the server reports the attributes in its folder list, and falls back to common names when it marks none (`Drafts`, `INBOX.Drafts`, `Entwürfe` …; `Sent`, `INBOX.Sent`, `Sent Items`, `Gesendet` …; `Trash`, `INBOX.Trash`, `Deleted Messages`, `Deleted Items`, `Papierkorb` …; `Archive`, `INBOX.Archive`, `Archives`, `Archiv`). An account without the folder a tool needs gets an error that says so and names the way out: `create_folder` with one of these names.

**Archive.** `archive_conversation` moves to the Archive folder and to nothing else. It does not fall back to Trash — providers empty Trash after some weeks, and with Trash found by its attribute such a fallback would reach every account that has no Archive folder. Gmail has none by design: there the target is All Mail (`\All`), which is what Gmail's own archive does; mux recognises Gmail by its `X-GM-EXT-1` capability and takes a folder marked `\All` on no other server, where it may be a view that accepts no mail. *Before this version a missing Archive folder meant Trash, where one of the names `Trash`, `INBOX.Trash` or `Deleted Messages` existed; such accounts now need an Archive folder.*

**Drafts are what carries the `\Draft` flag.** `send_draft` sends a message as it lies in the Drafts folder, so what counts as a draft decides what can be sent in the account's name. A mail client sets the flag when it stores a draft, and so do the draft tools; a message that was merely moved into the folder does not have it. `send_draft` therefore finds only flagged messages, and `move_conversation` moves only flagged messages into the Drafts folder — also into one it would create itself under one of the usual names — so a received mail cannot be filed there and sent on as its sender wrote it, with recipients no tool shows. A draft is sent by one call at a time: a second `send_draft` for it, while the first is still transmitting, is refused instead of sending it twice. `draft_id` is the Message-ID mux gives the draft; `send_draft` finds the draft by it, so it also finds a draft another client has edited as long as that client keeps the Message-ID. Two drafts with the same Message-ID are refused rather than guessed between.

`create_folder` also subscribes to the new folder, as mail clients do — many of them show subscribed folders only. On accounts that keep every folder below the inbox (`INBOX.Sent`, `INBOX.Trash` …) a folder at the top level is refused by the server; the error then names the place it can go (`INBOX.Projects`).

**Nothing is deleted for good.** Archive and delete move mail, and `delete_folder` takes empty folders only: IMAP's `DELETE` removes a folder together with every message in it, past Trash. A folder that still holds mail is emptied with `move_conversation` or `delete_conversation` first. The folders with a role — by the server's attribute, `\Junk`, `\All`, `\Flagged` and `\Important` included, or by being the one mux uses as Drafts, Sent, Trash or Archive — and the inbox are never deleted; a folder that only has a telling name (`Spam`) on a server that marks nothing is a folder like any other, and can be deleted when it is empty. The message count and the `DELETE` are two commands; IMAP has no way to delete a folder only if it is empty, so a message delivered in the instant between them would go with the folder.

**Attachments.** `get_conversation` and `list_attachments` read a message's structure (`BODYSTRUCTURE`), not its content: the text is fetched part by part, and an attachment is downloaded only by `get_attachment`. An attachment's `id` is the number of its part in the message (`2`, `1.2`); `size` is the part as transferred in the lists — a file in base64 is about a third larger than it is on disk — and the file's own size in the result of `get_attachment`. Everything that is not the message's text counts as an attachment: files, inline pictures (`isInline`), attached messages (one `.eml` each). The text is every `text/plain` or `text/html` part that is not a file, in the order of the message — text, a picture, more text is one text. What is shown has bounds: about 64 KiB of text and 16 text parts per message; a message that goes beyond says so in `contentError` and names the numbers of its text parts, which `get_attachment` reads in full. Only where a message offers the same text in several formats (`multipart/alternative`) is one taken: the plain one, else the HTML one with its markup removed (tags, scripts and style sheets go, character references are resolved; text a style sheet hides is text all the same). Text is converted to UTF-8 by its bytes, not by its label alone: bytes that are valid UTF-8 are read as UTF-8 also under a Western label or none, a charset mux knows is applied otherwise, and what fits neither is read as windows-1252. File names are decoded in both spellings servers pass on (RFC 2231 and RFC 2047, in the charsets mail uses); a part without a name is called `attachment-<id>`, with an extension for the common types. Reading never marks a message as read. `get_attachment` holds the attachment in memory while it delivers it. A message the server reports no structure for is read whole: its text is shown, its attachments are not known.

**Writing mail with attachments.** Every tool that writes mail takes `attachments`: files uploaded to mux as blobs (`blob:<id>`), or absolute paths on the machine running mux, each optionally as `{"file": …, "name": …}` to attach it under another name. A path reads with mux's own rights: any file mux may read can be attached — the folder an agent shares with mux is a convention, not a limit —, with one exception, mux's own directories: the configuration directory, which holds its credentials, and the state directory with its log, journal and blobs. (Files in its `output` directory, where a stdio instance leaves its results, can be attached.) The directory is recognised by what it is, not by how its path is written: a link to it, another case on a file system that ignores case, another mount point are the same directory, and a hard link to one of its files is that file. Every file read from a path is named in the log before the message goes anywhere, so the line is there also when a send fails or ends without an answer. A file is read from disk while the message is written — by the draft tools to Drafts, by the tools that send at once to the SMTP server and to Sent — and is not held in memory as a whole there; `send_draft` fetches the draft from the server and holds it in memory while it sends it. mux sets no size limit of its own; the mail server's applies, and a send compares the message with the maximum the SMTP server announces (`SIZE`) before anything is transmitted. A blob is deleted once the draft is stored or the message is sent, and kept after an error. A file whose size or modification time changes between the start of the call and the moment it is written ends that write: a draft is not stored, a message is not sent — and where the message has gone out already and only the copy for Sent is affected, the result is `sent: true` with a warning. An `.eml` or other `message/*` file given as an attachment travels as a file (`application/octet-stream`); to pass a message on as a message, forward it with `as_attachment`.

**Forwarding.** By default a forward quotes the original's text below the comment and attaches the original's attachments again, as their sender encoded them — where that can travel, the bytes are not decoded and encoded anew. What decides is the content, in whatever encoding the message names: a part with 8-bit bytes, a NUL, a stray line ending or a line over SMTP's 998 octets is decoded and written as base64; one that does not decode as what it claims goes along as opaque data (`application/octet-stream`). Of a part's `Content-Type` parameters only those that say how to read it are taken over (`charset`, `format`, …). The one exception is a message attached to the forwarded one: MIME does not allow it to be encoded, so it goes out unencoded (one that arrived encoded all the same is decoded) and, with 8-bit content, needs an SMTP server with 8BITMIME. What is quoted is plain text: an HTML layout and the place of inline pictures are not reproduced (the pictures travel as attachments). `include_attachments = false` forwards the text alone. `as_attachment = true` sends the original whole instead, as one `message/rfc822` attachment named after its subject — headers, formatting and attachments as received, with two changes: line endings are made CRLF, and a `Bcc` header is removed (a message from the account's own Sent or Drafts folder names its blind recipients there). A message with 8-bit content then needs an SMTP server with 8BITMIME; the two parameters cannot contradict each other (`as_attachment` with `include_attachments = false` is refused). A forward says "this is what I received", so whatever of the original cannot be read fails it: a message the server reports no structure for is not forwarded as if it had no attachments, and one whose text does not arrive in full, or is longer than what mux reads, is not quoted in part — the error names the ways that remain (`as_attachment` carries any message whole). The original's attachments are held in memory while the forward is written.

**Which message a reply answers.** Conversations are grouped by subject, and their order follows the `Date` header each sender sets — so "the latest message" can be one that only joined by subject. A draft may still default to it, because someone looks at the draft before it goes out; the tools that send at once need the `uid` of the message to answer (from `list_conversations` or `get_conversation`) and refuse a UID outside the conversation. The reply's `References` end at that message.

**Line endings on the wire.** Whatever is transmitted — a draft another client wrote, a part taken over from a received message — goes out with CRLF line endings only: a CR or an LF on its own becomes a CRLF. SMTP allows the two only as a pair, and a server that reads `<CR>.<CR><LF>` as the end of a message would take what follows for commands, in the signed-in session.

**Sending.** `allow_send` is the switch, `smtp_host` its precondition: `smtp_host` alone registers no send tool, and `allow_send` without `smtp_host` — or with a `user` that is not an email address, since it is the sender address — fails the connection with a message saying so. Switching `allow_send` off in the desktop app (also through its provisioning sync) removes the send tools at once, without a restart, and so does deleting the connection. mux signs in to the SMTP server with the IMAP user and password — implicit TLS on port 465, STARTTLS on any other port (a server without STARTTLS is refused; the password never travels unencrypted), AUTH PLAIN or LOGIN. The **Test** button signs in to both servers. After the server has accepted a message, mux stores a copy in Sent (skip it with `smtp_saves_sent = true` for providers such as Gmail that do this themselves) and, for `send_draft`, removes the draft — flagged `\Deleted` right after the server accepted the message, before anything else, because `send_draft` never sends a draft flagged `\Deleted`; a failure there is reported as a warning next to `sent: true`, never as an error, so an agent does not send twice. A draft whose header has line breaks other than CRLF is refused, so its Bcc cannot be misread. An error that leaves open whether the server accepted the message says so (`unclear whether sent`), and is logged. A session in which no byte moves for two minutes is given up — that bounds silence, not the size of a message: a large one on a slow line takes as long as it takes. A draft header mux and a mail parser could read differently — line breaks other than CRLF, white space before a field's colon — is refused rather than repaired. Recipients of a message mux composes are the addresses the call named; they are written into the header so that they read back as written, also where the local part needs quoting (`"taro..yamada"@example.jp`).

**Encoding.** mux writes plain-text mail with CRLF line endings, RFC 2047 encoded and folded headers and the display name from `from_name`; the `References` of a reply keep the first and the newest 19 Message-IDs of the conversation. A body with non-ASCII text is quoted-printable and a file is base64 in a `multipart/mixed` message, so what mux composes passes servers without 8BITMIME; a draft written by another client with 8-bit content is refused by such a server before anything is sent. An attachment's file name is written both ways clients read it: RFC 2231 in `Content-Disposition`, an RFC 2047 encoded-word in the `name` parameter of `Content-Type`. `Bcc` is a header of the draft; a send addresses those recipients and takes the header out of what it transmits, the copy in Sent keeps it.

**Moving and removing messages.** Archive, delete and move use `MOVE` (RFC 6851) where the server offers it. Without it — and for the draft cleanup after sending — the messages are copied where needed, flagged `\Deleted` and removed, and only they: with `UID EXPUNGE` where the server supports UIDPLUS. Plain `EXPUNGE` removes every message flagged `\Deleted`, so on a server without UIDPLUS mux takes the flag off the messages another client had marked, expunges, and sets it again; should the connection break in between, those messages are merely unmarked. If the copy succeeds and the removal fails, the error says that the messages are in both folders now — moving them again would copy them a second time.

**Connections.** Every tool call opens its own connection and closes it. It lives no longer than the call: when the caller gives the call up, the connection is closed, also in the middle of a command a server no longer answers, and the call returns — saying, where it cannot know, that the outcome of its last step is open. mux sets no timeout of its own on IMAP commands. A send does not depend on the mailbox connection once it has begun: should the IMAP server hang up while the message travels over SMTP, the message goes out and the result is `sent: true`, with warnings for what could not be done in the mailbox afterwards. Connections through a tunnel that knows no deadlines (SSH) work like any other. A reply leaves out of `In-Reply-To` and `References` a Message-ID too long for a header line (over 900 characters); it then threads on the rest of the chain.

**Log.** What a tool changes leaves a record of component `imap` in mux's log, with the account as `account`: messages moved (how many, from where, to where), a folder created or deleted, a draft stored, a message sent (its Message-ID and its recipients). A file `get_attachment` writes to a path is logged like every file written through `output_file`.

### Nylas

Mailboxes behind the [Nylas](https://developer.nylas.com/) REST API v3 — Gmail, Microsoft 365, Exchange, iCloud, Yahoo and plain IMAP accounts look the same to the agent, and the tools carry the names and parameters of the `imap` and `microsoft-graph` types (`list_conversations`, `get_conversation`, `create_reply_draft`, `send_draft`, …). The result shapes follow them where the API allows: ids are strings (Nylas message ids), `list_conversations` returns an object with a page token instead of a bare array, because Nylas pages threads by cursor. Nylas holds the provider connection (OAuth for Gmail and Microsoft, IMAP credentials otherwise) and keeps a rolling 90-day cache of IMAP mailboxes.

What the type adds is the **ball position**: a Nylas thread holds both sides of a conversation, the account's own replies included, and tracks the dates of its latest incoming and outgoing message. Every conversation therefore says whether the other side wrote last (`ball: "me"` — a reply is due) or this account did (`ball: "them"`); `lastFromMe` is the fact behind it. The other mail types list one folder without the account's own replies, so a thread answered from another client looks unanswered to them.

A connection runs in one of two modes, decided by its fields:

- **Grant mode** — `grant_id` names the connected mailbox, or `user` carries its address and mux looks the grant up through `GET /v3/grants`. One mailbox, a key bound to its grant, `allow_send` for that mailbox. The default, and the right choice wherever a connection serves someone else's mailbox: the key cannot reach anything but that grant.
- **Application mode** — neither `grant_id` nor `user` is set. The key is the application's key (or an IAM key bound to the application) and serves every grant of the application: the mail tools take a `mailbox` argument (address or grant id; while the application has exactly one valid grant it is the default), `list_mailboxes` without `mailbox` lists the grants, and the administration tools below appear. One key, every mailbox, one `allow_send` — meant for the owner of all the grants.

**Required fields**: `name`, `type`

**Optional fields**: `grant_id` (the connected mailbox), `user` (its address — the account's own address for the reply logic, and the grant lookup when `grant_id` is empty; read from the grant when empty), `region` (default: `us`; `eu` for applications in the EU region), `from_name` (applies to every mailbox of the connection), `allow_send` (default: false), `read_only` (default: false — reading and searching only: no archive, delete or move, no drafts, no sending, no `delete_grant`, no `api_request`; refused together with `allow_send`), `tunnel`, `instructions`

**Secret**: `{name}-token` in secret store — the Nylas API key, sent as Bearer token. Grant mode: an [IAM key](https://developer.nylas.com/docs/v3/auth/nylas-iam/) bound to the grant with an expiry, not the application-wide key. Application mode: the application's key, or an IAM key bound to the application.

```toml
# Grant mode: one mailbox
[[connections]]
name = "mailbox"
type = "nylas"
region = "eu"
grant_id = "00000000-0000-0000-0000-000000000000"
from_name = "Jane Doe"
allow_send = true

# Application mode: every grant of the application, mail tools take mailbox
[[connections]]
name = "mail-hub"
type = "nylas"
region = "eu"
from_name = "Jane Doe"
allow_send = true
```

**MCP tools exposed** (mail; in application mode each takes `mailbox`):

| Tool | Description |
|------|-------------|
| `{name}_list_conversations` | Conversations (threads) of a folder in Nylas' order (newest first; not guaranteed on Gmail), with `ball`, `lastFromMe`, `latestReceived`, `latestSent`, participants, folders, `draftIds` and the latest item (`latestMessage.id` is a message id unless `latestMessage.isDraft` is set — then it is a pending draft). Returns `{folder, conversations, nextPageToken}` (plus `mailbox` in application mode); an empty token is the last page. Parameters: `limit` (default 20, max 50), `page_token`, `folder` (name or id, default: the inbox), `unread`. |
| `{name}_get_conversation` | All messages of a conversation across folders, oldest first, with full body text (HTML rendered to text, links as `text (url)`), `fromMe`, folders and attachments (id, file name, type, size). Parameter: `conversation_id` (required). |
| `{name}_search_messages` | Search conversations. Plain text; on IMAP-backed accounts mux wraps it as IMAP `TEXT "…"`, Gmail and Microsoft take their own syntax. Results are conversations as in `list_conversations`, with `ball`. Parameters: `query` (required), `limit` (default 25), `folder`, `live` (IMAP: ask the server directly, beyond the 90-day cache; slow, one folder — the result is then the matching messages grouped by thread, marked `scope: "matches"`, without `ball`), `native` (pass the query through verbatim). |
| `{name}_list_mailboxes` | Folders (labels) with `messages` and `unseen` counts, ids and special-use attributes. Application mode without `mailbox`: the grants instead — `{mailboxes: [{id, email, provider, grantStatus, …}]}`. |
| `{name}_list_attachments` | Attachments of a message. Parameter: `message_id` (required). |
| `{name}_get_attachment` | Attachment content: written to `output_file` when given (absolute path, must not exist), otherwise inline as base64 up to 1 MiB. Parameters: `message_id`, `attachment_id` (required), `output_file`. |
| `{name}_archive_conversation` | *Not with `read_only`.* Archive the conversation's inbox messages: into the Archive folder where the mailbox has one; on Gmail by removing the INBOX label (the mail stays in All Mail); elsewhere without an Archive folder into Trash — the result names the folder. Parameter: `conversation_id` (required). |
| `{name}_delete_conversation` | *Not with `read_only`.* Move the conversation's inbox messages to Trash (not permanent). Parameter: `conversation_id` (required). |
| `{name}_move_conversation` | *Not with `read_only`.* Move the conversation's messages between folders (on Gmail: swap the source label for the target label, other labels stay). Parameters: `conversation_id`, `folder` (required; name or id), `source_folder` (default: the inbox), `create` (create the target folder, default: false). |
| `{name}_create_reply_draft` | *Not with `read_only`.* Reply draft to a message of the conversation (default: the latest), threaded on it by Nylas. Saved to Drafts, does NOT send. The reply goes to the message's Reply-To (its sender when it has none). Returns `draft_id`. Parameters: `conversation_id`, `body` (required), `reply_all`, `message_id`. |
| `{name}_create_forward_draft` | *Not with `read_only`.* Forward draft of a message of the conversation (default: the latest); the message's attachments are downloaded and attached (up to 3 MB in total, the limit of a JSON send) unless `include_attachments` is false. Saved to Drafts, does NOT send. Parameters: `conversation_id`, `to` (required, comma-separated for several), `body`, `message_id`, `include_attachments`. |
| `{name}_send_draft` | *Only with `allow_send`.* Send a draft; Nylas removes it and files the message in Sent. Parameter: `draft_id` (required). |
| `{name}_reply_send` | *Only with `allow_send`.* Reply and send in one step. Parameters as `create_reply_draft`, but `message_id` is required. |
| `{name}_forward_send` | *Only with `allow_send`.* Forward and send in one step. Parameters as `create_forward_draft`, but `message_id` is required. |

**MCP tools exposed** (administration, application mode only):

| Tool | Description |
|------|-------------|
| `{name}_get_grant` | One grant in full: address, aliases, name, provider, status, scope, settings, timestamps — invalid grants too. Parameter: `mailbox` (required; address or id). |
| `{name}_delete_grant` | *Not with `read_only`.* Delete a grant: the mailbox is disconnected from Nylas for good (its messages leave the cache, its ids stop working; for IMAP grants the stored password leaves Nylas with it — the mail stays at the provider). Parameter: `mailbox` (required). The grant list is read fresh; an address that more than one grant carries — whatever their status — needs the id. Nothing is deleted without the argument. |
| `{name}_list_connectors` | The application's connectors, one per provider: name, scope, settings, active credential id. |
| `{name}_list_webhooks` | The application's webhook subscriptions as Nylas reports them; a secret, should one appear, is dropped. |
| `{name}_api_get` | Raw GET on any `/v3/…` path including the query string — `grants/{id}/calendars`, `events`, `contacts`, the application, single webhooks. Parameters: `path` (required), `output_file`. The path is written plain (no percent-encoding, no `.` or `..` segments, no fragment; the query string may be encoded) and confined to `/v3/`; it goes to the API as written, segment by segment. |
| `{name}_api_request` | *Not with `read_only`.* Raw POST/PUT/PATCH/DELETE on any `/v3/…` path with a JSON body. Parameters: `method`, `path` (required), `body`. Same path rules. The message sends — `POST grants/{id}/messages/send`, `POST grants/{id}/drafts/{id}`, `POST domains/{d}/messages/send` — are refused whatever `allow_send` says: sending goes through the send tools. Without `allow_send` the calendar writes that mail participants are refused too: `send-rsvp`, and creating, updating or deleting an event unless the query carries `notify_participants=false` (the API's default is `true`). A grant deleted or changed through this tool leaves the connection's caches at once. |

**Which message a reply answers.** The tools that send at once need the `message_id` of the message to answer (from `list_conversations` or `get_conversation`) and refuse an id outside the conversation; drafts default to the latest message, because someone looks at a draft before it goes out. Nylas threads the reply from `reply_to_message_id` — on IMAP grants the message id Nylas hands out is the RFC 822 Message-ID the API asks for there. The result of a draft or a send carries the `thread_id` Nylas filed it in and a warning when that is not the conversation.

**Sending.** `allow_send` is the switch; there is no SMTP side — Nylas sends through the provider with the grant's credentials. In application mode it applies to every mailbox of the connection. Switching it off in the desktop app (also through its provisioning sync) removes the send tools at once, and so does deleting the connection. `sent: true` means Nylas accepted the message (`queued: true` when it answered 202 and sends asynchronously). A send that Nylas refused reads `not sent`; one whose request died without an answer, or that Nylas answered with a 5xx (the API documents 504 for the send endpoint), reads `unclear whether sent` — never a plain error an agent would retry. `reply_send` and `forward_send` carry an `Idempotency-Key` derived from the grant and the message, so an identical retry within Nylas' one-hour window returns the first answer instead of a second mail. A `send_draft` on a draft Nylas no longer has (sent or deleted already) says so without sending. The hosted Nylas MCP server's two-step confirmation hash is not part of this vocabulary — mux' own gate is `allow_send`.

**Mailboxes in application mode.** The grant list is read on first use and cached for five minutes (`list_mailboxes` and `delete_grant` read it fresh). Before a mail tool refuses a `mailbox` — unknown, or known as invalid — it reads the list once more, so a grant connected or reconnected a minute ago needs no restart. By address, a valid grant wins over an invalid one with the same address; two valid grants with the same address need the id. Each mailbox has its own address (`fromMe`, reply recipients, the From header), its own provider and its own folder cache; message and conversation ids belong to the mailbox they came from. `from_name` applies to every mailbox.

**Folders.** mux finds the inbox, Archive and Trash by the special-use attributes Nylas reports for every provider (`\Inbox`, `\Archive`, `\Trash`) and falls back to common names (`Archive`, `INBOX.Archive`, `Deleted Messages`, …); Drafts is wherever Nylas files a draft. Folder ids are stable per grant and cached for five minutes; `list_mailboxes` always reads them fresh. Gmail keeps a message under several labels at once: there, archive removes the INBOX label and move swaps the source for the target — the other labels stay. Everywhere else a message has one folder, which the move replaces.

**IMAP-backed accounts.** A message id is the mail's RFC 822 Message-ID, angle brackets included, and may hold `/`, `?` or `#` (CI notifications do). The tools that put it into a request path — `list_attachments`, and archive, move and delete per message — send it as one percent-encoded segment; `get_attachment` and the send tools carry it in the query or the body. The pass-through tools take their path as written and cannot address such a message. Nylas syncs the newest 90 days of every folder and builds threads from the mail headers (`References`, `In-Reply-To`), not from the subject. Conversations outside the window are not listed and `get_conversation` does not find them; `search_messages` with `live=true` queries the IMAP server itself (`query_imap`) and reaches older mail, one folder at a time and slowly. The thread list sees only the window.

The endpoints, query parameters and fields the type uses are listed in a registry and checked against Nylas' published OpenAPI document (`https://developer.nylas.com/openapi.json`) by the test suite — vendored snapshot in `internal/tools/testdata/nylas-openapi.json`, refreshed with `scripts/nylas-openapi-snapshot.sh`; the pass-through pair is the one path beside the registry, confined by path rules instead. The `Nylas API drift` workflow repeats the check weekly against the live document and, with the repository secrets `NYLAS_LIVE_KEY` and `NYLAS_LIVE_GRANT` set (plus the variable `NYLAS_LIVE_REGION=eu` for an EU grant), exercises the type against a real test grant (read, draft, delete the draft; `go test -tags notray,live ./internal/tools -run TestNylasLive`). The application mode has its own live test, run by hand with an application key: `NYLAS_LIVE_APP_KEY=… NYLAS_LIVE_REGION=eu go test -tags notray,live ./internal/tools -run TestNylasLive_Application` (the region as for the grant job).

### bunq

A [bunq](https://www.bunq.com/) bank account — personal or business — behind the [bunq public API](https://doc.bunq.com/): accounts with balances, payments, the event timeline, draft payments and statement exports, read with the owner's own API key. A try-out needs no real account: the sandbox host hands out test users.

What makes bunq a type of its own is the way in. Before the first read the API wants an **installation** (an RSA public key, answered with an installation token), a **device** (the API key, bound to the calling IP) and a **session** (a token that lives as long as the auto-logout time set in the app), and requests with a body are signed with the installation's RSA key. The type does all of that itself: it generates the key once and keeps it under the secret `{name}-private-key`, keeps installation, device and session under `{name}-api-context` (tied to the API host and the key, so a restart reuses them and a sandbox context never reaches production), signs every request that has a body, and signs in again when a session has run out or bunq refuses it. A connection whose key bunq refuses from this IP says so — the key is bound to the address of its first device registration (see [docs/setup/bunq.md](setup/bunq.md)).

**Money leaves an account only as a draft.** `create_draft_payment` files a transfer the account's owner accepts in the bunq app; nothing moves until then. bunq itself does not insist on the app: an API key may accept its own draft (`PUT …/draft-payment/{id}` with `status: ACCEPTED`), and the money moves at once — verified against the sandbox on 2026-11-08. The guarantee is therefore mux's, in code: the direct payment endpoints are not in the type's registry, the type never sends an acceptance, and `api_request` refuses payments, requests, cards, scheduled payments and every write to a draft other than creating one that needs an acceptance. There is no switch for this. The account's **daily limit** holds against the API too (an accepted draft and a direct payment are refused beyond it, sandbox 2026-11-08); the API could raise it, mux cannot — `api_request` refuses writes to `monetary-account…` — so a limit set in the app is the second layer under the key.

**Required fields**: `name`, `type`

**Optional fields**: `url` (default `https://api.bunq.com`; `https://public-api.sandbox.bunq.com` for the sandbox — the host only, mux appends `/v1`), `read_only` (default: false — reading tools only: no `create_draft_payment`, no `api_request`; `export_statement` stays, bunq keeps a record of each export), `tunnel`, `instructions`

**Secrets**: `{name}-token` in secret store — the API key from the bunq app (Settings → Developers → API keys). Created by mux: `{name}-private-key` (the RSA key, PKCS#8 PEM; a key supplied under that secret or through provisioning's `privateKey` is used instead) and `{name}-api-context` (installation token, server key, device id, session, and hashes of the RSA key and the API key — a context from another host or RSA key is dropped, a rotated API key keeps the installation and registers a new device). All three are deleted with the connection.

```toml
[[connections]]
name = "bank"
type = "bunq"
# url = "https://public-api.sandbox.bunq.com"   # the sandbox; production is the default
read_only = true
instructions = "Private current account. Budget questions start with list_payments since the first of the month."
```

**MCP tools exposed**:

| Tool | Description |
|------|-------------|
| `{name}_list_accounts` | The accounts the key sees — id, type (`bank`, `savings`, `joint`, …), description, IBAN, balance, currency, status — and the user they belong to (`user.id` is the `{user}` of the pass-through paths). Accounts that are not `ACTIVE` are hidden unless `include_closed` is set; the result says how many. |
| `{name}_list_payments` | Payments of an account, newest first: id, created, amount (negative for outgoing), currency, description, counterparty (IBAN, name, country), type, sub type, balance after, merchant reference, batch and schedule ids. Pages by id: `older_id` of the result continues towards the past, `newer_id` towards the present (on the newest page bunq's `future_url` id). Parameters: `account_id` (required), `count` (default 50, max 200), `older_id`, `newer_id`, `since` (YYYY-MM-DD — pages back until payments older than that day, at most 20 pages about a second apart because of bunq's rate limit; `since_reached` says whether the day was reached, and a page that fails returns the pages before it with `older_id` and a note). |
| `{name}_get_payment` | One payment as bunq returns it, avatars removed. Parameters: `account_id`, `payment_id` (required). |
| `{name}_list_events` | The user's event timeline, newest first — payments, requests, card transactions, draft payments and more — each with `object_type` and a reduced `object` (a Payment shaped as in `list_payments`; otherwise id, amount, description, status). Parameters: `account_id` (optional filter), `count`, `older_id`, `newer_id`, `status` (e.g. `FINALIZED`, `AWAITING_REPLY`). |
| `{name}_list_draft_payments` | Draft payments of an account with status (`PENDING` until accepted or rejected in the app) and entries (amount, counterparty, description); bunq's listing does not report the number of required accepts. Parameters: `account_id` (required), `count`, `older_id`, `newer_id`. |
| `{name}_export_statement` | bunq's own statement for a date range: `CSV` (default), `MT940` or `PDF`; `regional_format` `EUROPEAN` (default) or `UK_US` for the CSV. bunq generates it on request and keeps a record of every export (the tool therefore carries no read-only hint, but stays available on read-only connections) — the tool waits up to 30 s and otherwise returns the statement id with the path to fetch it later. CSV and MT940 come back inline up to 1 MiB unless `output_file` is set; a PDF needs `output_file` (`"blob"` or an absolute path; without a blob store an absolute path). Parameters: `account_id`, `date_start`, `date_end` (required), `format`, `regional_format`, `output_file`. |
| `{name}_api_get` | Raw GET on any `/v1/…` path including the query string, under the session (cards, request inquiries, scheduled payments, the user object, …). `{user}` in the path stands for the user id. Parameters: `path` (required), `output_file`. The path is written plain (no percent-encoding, no `.` or `..` segments, no `#`); the query string may be encoded. |
| `{name}_create_draft_payment` | *Not with `read_only`.* File a draft payment from an account to an IBAN: `amount` (two decimals), `counterparty_iban`, `counterparty_name`, `description` (up to 140 characters), optional `currency` (default `EUR`). Returns the draft id; the owner accepts or rejects it in the bunq app. The request is signed and carries an `X-Bunq-Client-Idempotency-Key` (one per call, kept across a session renewal), so a repeat files one draft; nothing is transferred by this call. |
| `{name}_api_request` | *Not with `read_only`.* Raw POST, PUT or DELETE with a JSON body, signed. Confined to the resources a draft-only connection may write: `draft-payment`, `note-text`, `note-attachment`, `customer-statement`, `export-annual-overview`, `export-rib` — and only where every resource segment of the path beyond `user` and `monetary-account…` is one of them (a note under `payment` is refused). A `draft-payment` may only be created: `POST` on the collection, with `number_of_required_accepts` of at least 1 and without `status`; `PUT` and `DELETE` on a draft are refused, because a `PUT` with `status: ACCEPTED` is the acceptance. Everything else — `payment`, `payment-batch`, `request-inquiry`, `schedule-payment`, `card`, the user and account settings — is refused before a request goes out. Parameters: `method`, `path` (required), `body`. |

**Paging.** bunq pages by id, not by cursor or offset: a list answers with `older_url` and `newer_url`, and the tools return the ids those carry as `older_id` and `newer_id`. `count` is capped at bunq's 200. `since` on `list_payments` turns that into a date window by paging back until a payment older than the day shows up (payments are listed newest first), at most 20 pages of `count`, about one page per second so bunq's limit of three reads per three seconds holds — the result says whether the day was reached and, when it was not (or a page failed), where to continue.

**Sessions and rate limits.** A session lasts the auto-logout time set in the bunq app (the user object reports it; a week is common) and is renewed shortly before it ends (five minutes, or a quarter of a short lifetime) or at once when bunq refuses it with "Insufficient authentication" — the call is then repeated once, raw pass-through and statement download included. bunq throttles per endpoint and IP (three reads per three seconds); a 429 comes back with that note, nothing is retried except inside a `since` walk, which stops and returns what it has. The installation is registered once per RSA key and host and persisted before the next step, so a refused device registration (wrong key, key bound to another IP) or a rotated API key never costs a second one; bunq allows only a few per day. bunq refusing the installation token itself (401 or 403 on the device or session registration — a revoked key) leads to one new registration.

The endpoints the type calls and the fields it decodes are listed in a registry and checked against bunq's published OpenAPI document ([github.com/bunq/doc](https://github.com/bunq/doc), `swagger.json` on the `develop` branch) by the test suite — vendored snapshot in `internal/tools/testdata/bunq-openapi.json`, refreshed with `scripts/bunq-openapi-snapshot.sh`; the registry holds no endpoint that moves money without the owner's acceptance, and a test pins that.

**Versions.** bunq signals no API version to a client: the path stays `/v1` (bunq: no version 2 planned, fields are added without a bump and removed only after a deprecation notice), the document's `info.version` reads `1.0` in every revision, and responses carry no version, deprecation or sunset header. Two things move: the **tag of the bunq/doc repository** (the document is regenerated per tag; `1.27.17.56` of 2025-04-17 at the time of writing, with `swagger.json` unchanged since — while the API itself kept moving: the idempotency header, the `CustomerStatement` wrapper and the deprecations below are not in it), recorded with the snapshot in `testdata/bunq-openapi.version` and compared by the report; and the **deprecations in the titles of bunq's API reference** (`[deprecated since YYYYMMDD]`), which `scripts/bunq-deprecations.sh` reads from `https://doc.bunq.com/sitemap.md`, filters to the resources the type uses and compares with the vendored `testdata/bunq-deprecations.txt` — a new one fails the drift job until it has been read (`--update` rewrites the list). The `bunq API drift` workflow runs both weekly and, because the document describes neither the response wrappers nor the fields a listing really carries, runs the type against the sandbox end to end (`go test -tags notray,live ./internal/tools -run TestBunqLive` — the sandbox hands out the test user, no secret needed): that live test pins the wrappers, the draft listing's shape, the refusal texts the session renewal relies on, and that `api_request` refuses the acceptance of a draft.

### Hetzner Cloud

One [Hetzner Cloud](https://www.hetzner.com/cloud) project behind the [Cloud API](https://docs.hetzner.cloud/reference/cloud): servers, images, ISOs, volumes, networks, firewalls, Floating and Primary IPs, Load Balancers, certificates, placement groups, SSH keys, locations, server types with prices and availability, the price list, actions and metrics — and the **DNS zones with their record sets** that the API carries since Hetzner DNS moved into the Cloud Console. Everything the `hcloud` CLI does against the Cloud API is reachable (Storage Boxes are not: they live behind a different API host).

The API is regular — every resource has a collection, an item, actions under `/{collection}/{id}/actions/{name}`, the same pagination and the same asynchronous Action — so the type describes the resources in a **registry** and offers a small set of tools that take the resource kind as an argument: `list`, `get`, `create`, `update`, `delete`, `action`, next to the DNS record tools, the action and metrics readers, `pricing` and a confined pass-through. The tool descriptions are generated from the registry, so what a tool says it takes is what the spec tests check against Hetzner's OpenAPI document. Ids may be given as the id or the name.

**Three guards, in code.** `read_only` keeps the reading tools only. **`allow_lifecycle`** (default off) admits the operations that cost money or destroy data or availability: creating billed resources (servers, volumes, Floating and Primary IPs, Load Balancers), every `delete`, `resize`, `change_type`, `rebuild`, the hard `poweroff` and `reset`, `create_image`, `enable_backup`/`disable_backup`, `delete_subnet`, converting a backup into a snapshot, and `import_zonefile` (it replaces every record set of a zone). Without it a writing connection still changes labels, names, reverse DNS, firewall rules, routes, attachments, protection, DNS records (record sets are plain writes — the DNS connection's job) and creates the free resources (networks, firewalls, SSH keys, placement groups, certificates, zones). **`protected_resources`** lists resources the connection never changes, acts on or deletes, whatever the other switches say: entries `name`, `kind:name` or a pattern with `*` (`server:prod-*`, `my-cell-01`), matched against the resource's name; record sets of a protected zone are covered with it. With guards set, every write reads the addressed resource once first, so the guard matches the name Hetzner knows — not the spelling of the call (a zone with a trailing dot or in upper case); snapshots and backups carry no name, so an `image:` entry matches their description. The pass-through `api_request` is classified by method and path against the same registry and refused where a tool would be; a write the registry does not know is admitted only with `allow_lifecycle`, and refused altogether on a connection with `protected_resources` when the path names no resource mux can check. The guards cover the resource a call addresses — an operation on another resource that references a protected one (attaching a volume to it, applying a firewall to it) is not covered; Hetzner's own `protection` (delete, rebuild, change) is the layer under that and is set with the `change_protection` action.

**Required fields**: `name`, `type`

**Optional fields**: `url` (default `https://api.hetzner.cloud`; the host only, the type appends `/v1`), `read_only` (default: false), `allow_lifecycle` (default: false; not together with `read_only`), `protected_resources` (list), `tunnel`, `instructions`

**Secrets**: `{name}-token` in secret store — an API token of the project (Hetzner Console → project → Security → API Tokens; permission Read, or Read & Write for a writing connection). Tokens are per project: a second project is a second connection.

```toml
[[connections]]
name = "hetzner-dns"
type = "hetzner-cloud"
# the project that holds the DNS zones: records are plain writes, zones are created
# without lifecycle; deleting a zone or importing a zone file would need allow_lifecycle.
# As for every type, an instructions line replaces the built-in instructions of the type.
instructions = "Zones example.com and example.dev. Point names with set_records."

[[connections]]
name = "hetzner-cells"
type = "hetzner-cloud"
read_only = true
protected_resources = ["server:cell-*", "volume:cell-*", "firewall:cell-*"]
# switch read_only off and allow_lifecycle on for the moment a new host is created
```

**MCP tools exposed**:

| Tool | Description |
|------|-------------|
| `{name}_list` | Resources of one kind as compact rows (id, name, status, type, location, IPs, labels, protection …) — `resource` is one of `server`, `image`, `iso`, `volume`, `network`, `firewall`, `floating_ip`, `primary_ip`, `load_balancer`, `load_balancer_type`, `certificate`, `placement_group`, `ssh_key`, `location`, `server_type`, `zone`. Filters: `name` (exact), `label_selector`, `sort` (comma-separated, `field:desc`), `filters` (the resource's own, e.g. `{"status": "running"}`, `{"type": ["snapshot", "backup"]}`, `include_deprecated`, `architecture`, `mode`); `page`/`per_page` (max 50) or `all` (up to 2000 rows); `full` returns the objects as the API sends them. Unknown filters are refused with the list of the resource's filters. |
| `{name}_get` | One resource as the API returns it, by id or name. A `server_type` carries prices and availability per location (`locations[].deprecation`, `prices[]`), a `zone` its nameservers and delegation status. |
| `{name}_list_actions` | Actions (command, status, progress, started, finished, resources, error): of a resource (`resource` + `id`) or of a kind (`resource`) with `status`, `sort` (oldest first unless `id:desc`), `page`, `per_page`; or exactly the actions named in `ids` (the project-wide endpoint takes ids and nothing else). |
| `{name}_get_action` | One action by id. |
| `{name}_wait_action` | Poll actions (`ids`) until none is running, up to `timeout` seconds (default 60, max 600) — for a create, delete or action that returned a running action. |
| `{name}_metrics` | Time series of a `server` (`cpu`, `disk`, `network`) or `load_balancer` (`open_connections`, `connections_per_second`, `requests_per_second`, `bandwidth`) between `start` and `end` (RFC 3339), optional `step`. |
| `{name}_pricing` | The price list: currency, VAT rate, IPs, images, volumes, backup surcharge, server and load balancer types per location. `server_types` (names) and `location` narrow it. |
| `{name}_list_rrsets` | Record sets of a zone (name, type, ttl, records, labels, protection) with `name`, `type`, `label_selector`, `sort`, paging or `all`. |
| `{name}_get_rrset` | One record set by `zone`, `name` (relative, `@` for the apex) and `type`. |
| `{name}_zonefile` | The zone as a BIND zone file, generated by Hetzner. |
| `{name}_api_get` | Raw GET on any `/v1/…` path including the query string (network members, new API surface); `output_file` saves the response. |
| `{name}_create` | *Not with `read_only`.* Create a resource from a JSON `body`; the description lists the fields per kind. Servers, volumes, Floating and Primary IPs and Load Balancers need `allow_lifecycle`; networks, firewalls, certificates, placement groups, SSH keys and zones do not. Returns the object, the actions (waited for by default, `wait`/`timeout`) and extras such as `root_password`. |
| `{name}_update` | *Not with `read_only`.* PUT on a resource: `name`, `labels` (replace the set), `description`, `auto_delete`, `expose_routes_to_vswitch` per kind; converting an image's `type` to `snapshot` needs `allow_lifecycle`. |
| `{name}_delete` | *Needs `allow_lifecycle`.* Delete a resource; servers, load balancers and zones answer with an action that is waited for, the rest with 204. |
| `{name}_action` | *Not with `read_only`.* Run an action (`resource`, `id`, `action`, `params`) and wait for it; the description lists every action per kind with its body and marks the lifecycle ones (†). Required params are checked before the request. |
| `{name}_set_records` | *Not with `read_only`.* Set the records of a record set in one step: creates it when the zone has none of that `name` and `type`, otherwise replaces the records (`set_records`) and, when `ttl` differs, changes the TTL (checked against 60…2147483647 before anything is written; a TTL change that fails after the records were replaced is reported next to the `set_records` action, as an error). Records are values or `{value, comment}`. |
| `{name}_create_rrset` · `{name}_update_rrset` · `{name}_delete_rrset` | *Not with `read_only`.* Create a record set (`records`, `ttl`, `labels`), update its `labels` (the PUT takes nothing else; the TTL changes through `rrset_action change_ttl` or `set_records`), delete it — plain writes. |
| `{name}_rrset_action` | *Not with `read_only`.* `set_records`, `add_records`, `remove_records`, `update_records` (comments), `change_ttl`, `change_protection` on a record set. |
| `{name}_import_zonefile` | *Needs `allow_lifecycle`.* Replace every record set of a zone with a BIND zone file; change-protected sets make the import fail. |
| `{name}_api_request` | *Not with `read_only`.* Raw POST, PUT or DELETE with a JSON body, classified against the registry: a delete, a create of a billed resource, a lifecycle action and any unknown write need `allow_lifecycle`; a protected resource is refused. Actions are not waited for. |

**Actions and waiting.** Changes are asynchronous: the API answers with an `action` (or `actions`, plus `next_actions` on a server or volume create) whose status moves from `running` to `success` or `error`. The writing tools wait by default, polling `GET /actions?id=…` — after one, one, two, two, three and then every five seconds — up to `timeout` (default 60 s, max 600 s), and return the final actions; a wait that runs out returns the running ids with a note for `wait_action`. An action that ended in `error` makes the result an error result with the API's error inside.

**Names, paging, limits.** Names are unique per project, so every `id` argument takes a name too (zones take it in the path, the rest is looked up with the collection's `name` filter). Lists page with `page`/`per_page` (the API's cap is 50) and report `total_entries` and `next_page`; `all` follows up to 40 pages. Results above 256 KiB go to a blob with the first part inline. The project's budget is 3600 requests per hour (one refills per second); results carry a note below 360 remaining, a 429 is reported with the time the budget is full again and never retried; a `conflict` (409 — the API applied nothing and asks for a retry) is retried once for every method, a gateway failure (502, 504) or a transport failure once for GET and PUT only — a POST creates a resource or starts an action, a DELETE would answer 404 the second time, and a lost response does not mean a lost request — a POST or DELETE that ends in a gateway or transport failure says so ("the request may have gone through — read the resource or list_actions before repeating it"). Redirects are not followed. Hetzner's errors come through with status, code, message and details (`invalid_input` names the field), plus a hint for `protected`, `locked`, `unauthorized`, `forbidden` and `deprecated_api_endpoint`.

**Drift.** The registry is the contract: `scripts/hetzner-openapi-snapshot.sh` vendors Hetzner's [OpenAPI document](https://docs.hetzner.cloud/cloud.spec.json) (prose, examples and code samples stripped) under `internal/tools/testdata/hetzner-openapi.json`, and the spec tests (`TestHetznerCloud_Spec*`) hold the type against it in both directions — every path, method, query parameter, body field (with its required mark), summary field, filter value and record type the type names must be in the document and must not be deprecated; the response fields the handlers decode (list wrappers, `meta.pagination`, actions, zone file, metrics, pricing) must be there; and every non-deprecated operation, every query parameter and every required body field of the document must be in the registry (178 endpoints against 190 operations, 12 of them deprecated, at the time of writing; optional body fields the registry does not describe are reported). The `Hetzner Cloud API drift` workflow runs the same tests against the live document every Monday and prints `scripts/hetzner-openapi-report.sh` (paths added or removed, methods changed, operations newly deprecated): a rename or removal fails there before it fails a user, new API surface shows up as "not built yet" (the coverage test only logs it against the live document), and a deprecation is read before Hetzner answers `410 deprecated_api_endpoint`. The document carries no version that moves (`info.version` stays `1.0.0`); the snapshot records the sha256 of the normalized document and the fetch date in `hetzner-openapi.version`.

### Meilisearch

Connects to a Meilisearch instance and exposes hybrid search (keyword + semantic) over an index. Useful for knowledge bases with vector embeddings configured.

**Required fields**: `name`, `type`, `host`, `database` (index name)

**Optional fields**: `port` (default: 7700), `secure` (default: false), `tunnel`, `instructions`

**Secret**: `{name}-token` in secret store (API key, optional for unauthenticated instances)

**Index requirements**: The `path` attribute must be configured as filterable in the Meilisearch index for the `read` tool to work. Hybrid search requires an embedder named `openai` configured on the index.

```toml
[[connections]]
name = "documentation"
type = "meilisearch"
host = "localhost"
port = 7711
database = "docs"
instructions = "Semantic search over documentation. Use when grep is insufficient."
```

**MCP tools exposed**:

| Tool | Description |
|------|-------------|
| `{name}_search` | Hybrid search (keyword + semantic) over the index. Parameters: `query` (required), `limit` (optional, default 5, max 20). Uses `semanticRatio: 0.7` for balanced keyword/semantic weighting. |
| `{name}_read` | Read a full document by its path. Parameter: `path` (required, as returned by search results). Uses a filter-based exact match. |

### Supabase

One [Supabase](https://supabase.com) project over the Management API (`https://api.supabase.com`): Edge Functions listed, read back, deployed and deleted; database migrations from a checkout; function secrets; SQL against the project's Postgres; the unified log stream. The type exists for the deploy — the API takes a function as a multipart request with one part per source file and bundles on the server, and mux collects those files the way the supabase CLI does, so a function deployed from an agent carries the same files as one deployed with `supabase functions deploy`. Nothing passes through the model but a path or a blob id: from a machine that does not share mux's disk — a container, another host — the checkout reaches mux as a tree blob (`tar -C <project root> -cz supabase | curl … '/blob?tree=1'`, see [blobs.md](blobs.md)).

**Required fields**: `name`, `type`, `project_ref` (the project's reference — 20 lowercase letters, the id in the dashboard URL `supabase.com/dashboard/project/<ref>`; not necessarily the `project_id` of `supabase/config.toml`, which names the local stack)

**Optional fields**: `url` (default `https://api.supabase.com`), `read_only` (default: false — no deploy, no delete, no `migrations_apply`, no secret writes, SQL on the read-only endpoint), `tunnel`, `instructions`

**Secret**: `{name}-token` in secret store — an access token for the Management API, sent as Bearer token. Use a **fine-grained token** scoped to the project with the permissions the tools need (Edge Functions, Secrets, Database, Logs) rather than an account-wide personal access token, which opens every project the account can see.

```toml
[[connections]]
name = "supabase-app"
type = "supabase"
project_ref = "abcdefghijklmnopqrst"
instructions = "Production project of the app. hello-world is the public webhook; deploy it only after the dry run matches the CLI's file list."
# Token stored as secret (key: "supabase-app-token")
```

**MCP tools exposed** (reading):

| Tool | Description |
|------|-------------|
| `{name}_project` | The project: ref, name, region, status, organization, database host; whether the connection is read-only. |
| `{name}_functions_list` | Edge Functions with slug, status, version, `verifyJwt`, entrypoint and import map paths as deployed, created/updated (UTC). |
| `{name}_function_get` | One function: metadata and the source files the server holds (paths as uploaded, sizes). Parameters: `slug` (required), `file` (one file inline, text ≤ 256 KB), `output_dir` (write all files there, never overwriting — or `"blob"` to receive them as one tree blob, a tar.gz). A function deployed as a pre-built bundle reports `bundle` instead of files; `output_dir` writes the bundle. |
| `{name}_secrets_list` | Secret names with their update time. Values are never returned. |
| `{name}_sql_query` | SQL through the API, rows as JSON. Parameters: `query` (required), `parameters` (positional, optional), `read_only`. On a read-only connection every query runs on the read-only endpoint (as `supabase_read_only_user`); otherwise `read_only=true` gives the same guarantee. Results are not paged — add `LIMIT`. |
| `{name}_migrations_list` | The migration history (`supabase_migrations.schema_migrations`): version and name, oldest first. |
| `{name}_migrations_pending` | The migration files of a checkout (`supabase/migrations/<version>_<name>.sql` under `path` — a tree blob or a local directory) against the history: what is pending, in apply order, what is applied and under which history entry, and history entries no file accounts for. Changes nothing. |
| `{name}_logs` | The unified log stream for a window of at most 24 hours (default: the last hour), newest first. Parameters: `source` (default `function_logs`; `function_edge_logs`, `edge_logs`, `postgres_logs`, `auth_logs`, `storage_logs`, `realtime_logs`), `function` (slug, for the two function sources), `search` (message contains), `start`, `end`, `limit` (default 100, max 1000), `sql` (your own ClickHouse SQL over the table `logs` instead of the built query — `source`, `function`, `search` and `limit` do not apply then; only the window does). The result shows the SQL that ran. |

**MCP tools exposed** (when `read_only = false`):

| Tool | Description |
|------|-------------|
| `{name}_function_deploy` | Deploy from a checkout. Parameters: `path` (the project root — the directory that contains `supabase/` — as `blob:<id>` of a tree uploaded with `?tree=1`, or an absolute path on the machine running mux), `slug` (required), `verify_jwt`, `dry_run`. Returns the function before and after (the version advances), the files uploaded with sizes, the metadata sent, and warnings for imports that were skipped. A tree blob is deleted once the deploy succeeded; a dry run leaves it. |
| `{name}_function_delete` | Delete a deployed function; its URL stops answering at once. Parameter: `slug`. |
| `{name}_secrets_set` | Create or update secrets. Parameters: `env_file` (`blob:<id>` of a dotenv file uploaded to mux — deleted as soon as it is read, whatever the API answers — or an absolute path of one on the machine running mux named `.env`, `.env.<name>` or `<name>.env`; the values never pass through the conversation, and an error names a line number, never a line), `secrets` (name → value, merged; the call wins on a duplicate). Names are environment variable names; `SUPABASE_*` entries of an env file are skipped and reported, in the call they are refused; at most 100 per call. |
| `{name}_secrets_delete` | Delete secrets by name. Parameter: `names`. |
| `{name}_migrations_apply` | Apply pending migration files from a checkout (`path`: a tree blob or a local directory) through the API: the SQL runs on the project's database and the migration is recorded in the history under the file's stem as name; the server assigns the version. Parameters: `path` (required), `file` (one migration, by stem or version), `dry_run` (list what would run with size, approximate statement count and sha256). Every pending file in file order without `file`; stops at the first error — the files before it are applied and recorded, the failing one is not. A tree blob is deleted once every pending migration ran; a failure, a dry run, or a run limited to one `file` while others stay pending leaves it for the next call. |

**What a deploy uploads.** The CLI's rules (`apps/cli/src/shared/functions/deploy.ts` in `supabase/cli`), reproduced in `internal/tools/supabase_deploy.go`:

- the entrypoint — `supabase/functions/<slug>/index.ts`, or `entrypoint` from `[functions.<slug>]` in `supabase/config.toml`;
- its import graph: `import`/`export … from "…"` and `import("…")` with a relative or absolute specifier whose last segment has a dot (so `../_shared/cors.ts` and everything it imports; `npm:`, `jsr:`, `https:` and bare specifiers are the server's business), resolved through the import map first;
- the import map, when the function has one: `import_map` from config.toml, else `deno.json`/`deno.jsonc` next to the entrypoint, else `supabase/functions/import_map.json` — an `import_map.json` next to the entrypoint is refused, as the CLI refuses it — and the local targets of that map, directories in full (symlinked subdirectories are not descended; `.env` files in such a directory are skipped with a warning, where the CLI would upload them);
- the files matching `static_files` patterns from config.toml, with the CLI's glob: `*` and `?` within a segment, `[…]`, and `**` for anything including slashes — so `assets/**/*.html` needs a directory between `assets` and the file.

`[functions.<slug>]` in config.toml supplies `entrypoint`, `import_map`, `static_files`, `verify_jwt` and `enabled`; a `[remotes.<name>]` block whose `project_id` is the connection's project overlays it, as the CLI applies it for the linked project.

Every name is anchored at the project root with forward slashes (`supabase/functions/hook/index.ts`), and so are `entrypoint_path`, `import_map_path` and `static_patterns` in the metadata. The boundary of the walk is the nearest git root above the project root, or the project root itself — but a file above the project root would need a `..` in its name and is refused, and a file outside the git root is skipped with a warning; so in practice everything comes from under the project root. Symlinks are resolved before that check: a link pointing out of the checkout is skipped, never uploaded, and the upload reads the resolved path. Here mux is stricter than the CLI, which also admits the directory of an import map outside the checkout (a prepared `deno.json` could use that to upload `~/.ssh/id_rsa` through a symlink) — mux refuses an import map outside the git root instead. `verify_jwt` is sent when config.toml declares it or the call passes it; otherwise the deployed function's setting is kept — a deploy never silently switches JWT verification. `dry_run` returns the plan without uploading; comparing it with `supabase functions deploy <slug> --debug` (or with `function_get` after a CLI deploy) is the way to confirm both tools agree on a function before the first deploy from mux.

**Migrations and the two writers.** The CLI's `db push` records a migration under the file's own version (the timestamp in its name); the API, which Lovable and `migrations_apply` use, assigns the version itself and keeps only the name — as the full file stem or, in newer Lovable entries, only the part after the timestamp. `migrations_pending` therefore pairs files and history entries one-to-one — first by version, then, among the entries still free, by file stem or name part — and `migrations_apply` sends the stem as the name so a later run recognises it either way. One-to-one matters with the CLI's history, where a repeated name (`supabase db pull` writes `<ts>_remote_schema.sql` every time) must not mark a new file as applied. Files older than the newest applied migration are listed as `olderThanLatestApplied` and applied anyway if you ask — the CLI would refuse them without `--include-all`. A migration whose request gets no answer (a timeout on a long `create index`, a dead connection) is reported with state `unknown` and the run stops: the server may still be running it, and the history, not a retry, says whether it ran — the tool reads the history back and says so when the entry is already there. An error the server answered with means the SQL did not run (one transaction per migration). A project whose history was written through the API cannot be pushed with the CLI afterwards (every file looks pending there); one written by the CLI reads fine here. `dry_run` on the deploy compares the plan with the files of the deployed version, anchored at the functions directory on both sides (`comparison.sameFiles`), since the server hands the files back as `functions/…` whatever the upload was named.

**Reading a function back.** `function_get` asks the API for the source files (`Accept: multipart/form-data`) and lists them with the paths they were uploaded under — the same anchoring. A function deployed by an old CLI as a pre-built eszip has no source files on the server; `output_dir` then writes the bundle.

**Secrets** are the project's function secrets (environment of the Edge Functions). `secrets_list` strips the values the API returns; `secrets_set` prefers an `env_file` — a dotenv file uploaded to mux as a blob (deleted the moment it is read, whatever the API answers) or a file on mux's disk — so a key copied from a dashboard goes to Supabase without appearing in a tool call. Functions see new values on their next invocation.

**Rate limit.** The Management API allows 60 requests per minute per token. HTTP 429 is retried up to three times (four requests in all) with the server's `Retry-After` (capped at 30 s), also for a deploy, whose body is re-read from disk. A redirect to another host is refused, so a request body is never replayed elsewhere; `url` takes plain `http` for loopback hosts only.

The endpoints, query parameters and fields the type uses are listed in a registry and checked against Supabase's published OpenAPI document (`https://api.supabase.com/api/v1-json`) by the test suite — vendored snapshot in `internal/tools/testdata/supabase-openapi.json`, refreshed with `scripts/supabase-openapi-snapshot.sh`; the `Supabase API drift` workflow repeats the check weekly against the live document and, with the repository secrets `SUPABASE_LIVE_TOKEN` and `SUPABASE_LIVE_REF` set, exercises the type read-only against a real project (`go test -tags notray,live ./internal/tools -run TestSupabaseLive`; the CI log carries counts only — `SUPABASE_LIVE_VERBOSE=1` prints names and paths for a local run).

## Proxy Connections

### MCP Proxy

Connects to an upstream MCP server, discovers its tools, and re-exposes them with a `{name}_` prefix. Supports Bearer token, custom-header, HTTP Basic, and OAuth 2.0 + PKCE authentication.

**Required fields**: `name`, `type`, `url`

**Optional fields**: `oauth` (default: false), `token_scheme`, `basic_suffix`, `token_header`, `headers`, `tunnel`, `instructions`

**Secret**: `{name}-token` in secret store (token auth) or `{name}-oauth-token` (OAuth)

Auth precedence for the `{name}-token` secret:

- **Bearer** (default) — `Authorization: Bearer {token}`.
- **`token_scheme = "basic"`** — `Authorization: Basic base64({token}:{basic_suffix})`. The token is the Basic *username* and `basic_suffix` a fixed constant, which is the common API-token-as-Basic idiom (Graylog uses `token`, GitHub `x-oauth-basic`, Stripe an empty value). This lets a user supply just their **raw token** — mux does the base64 encoding — so it is the right choice for a per-user token on a provisioned connection.
- **`token_header = "X"`** — sends the token verbatim under header `X` (e.g. `x-goog-api-key`).

Any other `token_scheme` is refused, and so is a token that holds a private key: the connection is skipped, and the log says why. Up to v0.57.0 an unknown scheme was sent as Bearer.

`headers` adds extra static headers on every request; the token header wins over a static header of the same name.

When `tunnel` is set, the upstream connection is dialed through that tunnel (WireGuard or SSH) — required for MCP servers that are only routable on an internal network. This is fail-closed: if the tunnel is unavailable the proxy is skipped rather than connected directly.

```toml
# Bearer token proxy
[[connections]]
name = "youtrack"
type = "proxy"
url = "https://instance.myjetbrains.com/mcp"

# Basic-auth proxy over an internal tunnel — each user sets only their raw token
# via: secret_set {name}-token = "<raw access token>"
[[connections]]
name = "internal-logs"
type = "proxy"
url = "https://logs.internal.example.com/api/mcp"
token_scheme = "basic"
basic_suffix = "token"
tunnel = "office-vpn"

# OAuth proxy
[[connections]]
name = "sentry"
type = "sentry"
url = "https://mcp.sentry.dev/mcp"
```

**MCP tools exposed**: All tools from the upstream server, prefixed with `{name}_`.

URLs ending in `/sse` use SSE transport; everything else uses Streamable HTTP.

OAuth proxies need a one-time login in a browser. The desktop app starts it with **Authorize** on the connection card; a headless instance has no UI, so open `http://localhost:7700/oauth/start?connection={name}` yourself (adjust the port). Either way the provider redirects back to `/oauth/callback` on the local port, the token is stored as `{name}-oauth-token`, and the connection mounts without a restart.

Proxy-type aliases (`youtrack`, `sentry`, `netdata`, `notion`, `asana-mcp`, `higgsfield`) behave identically to `proxy` but provide semantic clarity. `youtrack` proxies JetBrains' built-in YouTrack MCP server; for issue work prefer the native [YouTrack REST](#youtrack-rest) type. `sentry` and `notion` additionally default `oauth = true`. `asana-mcp` defaults `oauth = true` and URL to `https://mcp.asana.com/v2/mcp`. `higgsfield` defaults `oauth = true`, URL to `https://mcp.higgsfield.ai/mcp`, and scopes to `openid email offline_access` (the `offline_access` scope obtains a refresh token, so the proxy keeps working without re-authentication).

### Google Workspace

Proxies tools from a local [google_workspace_mcp](https://github.com/taylorwilsdon/google_workspace_mcp) server. Provides access to Gmail, Google Drive, Docs, Sheets, Calendar, and Tasks. The upstream server handles Google OAuth 2.0 — no token is needed in mux.

**Required fields**: `name`, `type`, `url`

**Optional fields**: `instructions`

```toml
[[connections]]
name = "google-workspace"
type = "google-workspace"
url = "http://localhost:8000/mcp"
```

**MCP tools exposed**: All tools from the upstream google_workspace_mcp server, prefixed with `{name}_`. Typical tools include Gmail search/send/draft, Drive file management, Docs read/write, Sheets operations, Calendar event management, and Tasks CRUD.

**Prerequisites**: The google_workspace_mcp server must be running locally with valid Google OAuth credentials before mux can connect. See [`google-workspace-setup.md`](google-workspace-setup.md) for the full setup guide.

### HTTP

Generic HTTP client for any REST API. Useful for internal APIs or services without a dedicated connection type.

**Required fields**: `name`, `type`, `url`

**Optional fields**: `read_only` (default: false), `token_scheme`, `basic_suffix`, `token_header`, `scopes`, `headers`, `insecure_skip_verify` (default: false), `tunnel`, `instructions`

**Secret**: `{name}-token` in secret store (optional auth token; with `token_scheme = "google-service-account"` the JSON key file, required)

By default, the token is sent as `Authorization: Bearer {token}`. Set `token_header` to use a custom header name instead (e.g. `x-goog-api-key` for Google APIs). Set `token_scheme = "basic"` to send `Authorization: Basic base64({token}:{basic_suffix})` — the token is the Basic username (see the MCP Proxy section for the idiom). Set `token_scheme = "google-service-account"` to [sign in as a Google service account](#google-apis-with-a-service-account). Any other scheme is refused (up to v0.57.0 it was sent as Bearer), and so is a token that holds a private key under another scheme — it would be sent to the API as it is.

Use `headers` for extra headers the API requires on every request, e.g. API version headers. The token header always wins over a custom header of the same name.

```toml
[[connections]]
name = "internal-api"
type = "http"
url = "https://api.internal.example.com"
token_header = "x-api-key"
instructions = "Internal product API. Use /api/v1/products to list products."

[connections.headers]
"Notion-Version" = "2022-06-28"
```

**MCP tools exposed**:

| Tool | Description |
|------|-------------|
| `{name}_get` | HTTP GET request. Parameters: `path` (required), `output_file` (optional — save response to file). |
| `{name}_request` | HTTP request with body (POST, PUT, PATCH, DELETE). Parameters: `path`, `method`, `body` (JSON), `output_file`, and for uploads `file_path`, `file_field` (default `file`), `form_fields`. Available unless `read_only = true`. |

Both tools support an optional `output_file` parameter. When set to an absolute path, the response body is streamed to that file (no size limit) and only metadata (status, content-type, path, size) is returned; set to `"blob"`, the body is stored as a [blob](blobs.md) the agent fetches from mux. Useful for large responses like images or binary data. Without it, a body longer than 100 KB comes back as a 100 KB preview plus the blob holding all of it.

#### Google APIs with a service account

Search Console, Google Ads, Analytics and most other Google APIs take no fixed API key but a short-lived access token. With `token_scheme = "google-service-account"` mux gets that token itself: the secret `{name}-token` holds the contents of the service account's JSON key file, `scopes` names the OAuth scopes, separated by spaces. mux signs in on the first request, keeps the access token in memory and replaces it a minute before it expires (one that lives less than two minutes, at half its life); a token the API answers with 401 is dropped, and the next request signs in again. The key itself is only used to sign and goes to nobody.

```toml
[[connections]]
name = "search-console"
type = "http"
url = "https://searchconsole.googleapis.com"
token_scheme = "google-service-account"
scopes = "https://www.googleapis.com/auth/webmasters.readonly"
instructions = "Google Search Console. GET /webmasters/v3/sites lists the properties; POST /webmasters/v3/sites/{property, URL-encoded}/searchAnalytics/query returns clicks and impressions."
```

- **Access** comes from the product, not from the scope alone: add the service account's address (`client_email`) as a user there, e.g. in the Search Console property.
- **Read-only access** is set at Google — a read-only scope where the API has one, and a reading role for the service account. `read_only = true` removes the `request` tool, and several Google APIs send their queries as POST (`searchAnalytics/query` does).
- **Google Ads** (scope `https://www.googleapis.com/auth/adwords`) needs a `login-customer-id` header when the service account reaches the customer through a manager account; set it in `headers`. Google ended developer tokens in September 2026, the Cloud project's access level takes their place.
- `url` must be `https`, and neither `token_header` nor `insecure_skip_verify` can be combined with this scheme.
- With `tunnel` set, the sign-in goes through the tunnel as well, so Google's token endpoint has to be reachable from its far end.

Google Tag Manager has a [type of its own](#google-tag-manager) with the same sign-in.

#### TLS certificates

mux verifies the server's certificate, through a tunnel too. For an internal host with its own CA, add that CA to the trust store of the machine mux runs on. Where that is not possible, `insecure_skip_verify = true` accepts any certificate on this one connection: whoever can answer in the host's place then receives the token and every uploaded file. mux logs a line for each connection that has it set.

Up to v0.57.0 the `http` type never verified certificates. A connection to a host with a self-signed certificate or a private CA fails after the update until one of the two is done; the error says so. For a provisioned connection the switch is set on the [provisioning server](provisioning.md#connection-object).

#### Uploading files

`{name}_request` — and the `request`/`post` tools of the OpenAI, Recraft and Ideogram connectors — can send a file as `multipart/form-data`. This is the counterpart of `output_file`: the model names a blob or a path, mux moves the bytes, and the file never passes through the conversation.

- `file_path` — `blob:<id>` of a blob the agent uploaded to mux (`POST /blob`, see [blobs.md](blobs.md)), or the absolute path of a local file (supports `~`) where agent and mux share a disk. Setting it switches the request to multipart; `body` is not allowed in this mode. A blob is deleted once the upload got a 2xx; a failed upload leaves it for the retry.
- `file_field` — form field the file is sent under (default `file`; Ideogram uses `image`).
- `form_fields` — the other text parts as a JSON object of scalars, e.g. `{"title": "Banner", "public": true}`. Numbers and booleans are sent as their JSON text; `null` and nested values are rejected.

The file is streamed with an exact `Content-Length`; the part carries the blob's name (or the file's base name), and its `Content-Type` comes from the upload's declared type or the name's extension, or from the first bytes when neither says. The result reports what went out (`Uploaded banner.png as "file": 70123 bytes, image/png`). Auth headers and redirect handling are the same as for JSON requests, and a 307/308 replays the body from disk; the one difference is `Content-Type`, where a header configured on the connection gives way to the multipart boundary.

Uploads run on their own time budget of 30 minutes instead of the 30–60 seconds a JSON round trip gets, so a large file on a slow link is not cut off (100 MB at 1 MB/s take under two minutes). The budget exists for one case: a server that accepts the connection and then stops reading. No other timer covers that — the transport's response-header timeout (30 s) starts only once the body has been written in full, and the stdio transport has no per-request deadline that would otherwise end the call. When it fires, the tool result says so in plain words (`upload aborted after 30m0s: … did not finish taking N bytes of …`) rather than Go's "awaiting headers", and mux logs the abort (component `http`). There is no size limit on the mux side; the target API enforces its own.

A path is resolved by the mux process, not by the caller — in a container, where the agent's disk is not mux's, use a blob (see [blobs.md](blobs.md) and [container.md](container.md#configuration)). One file per request; `form_fields` without `file_path` is an error rather than a form-encoded body.

### Google Gemini

Dedicated connector for the Google Gemini API with automatic image handling. Text responses are returned inline; generated images are decoded from base64 and stored as [blobs](blobs.md) — the result names them, and images up to 5 MB come back as image content as well — or written under `output_dir` when the call names a directory on mux's disk (a stdio instance without a store writes them to the config directory's `output/`, as before). Input images for editing are blobs (`blob:<id>`) or local paths.

**Required fields**: `name`, `type`

**Optional fields**: `url` (default: `https://generativelanguage.googleapis.com/v1beta`), `tunnel`, `instructions`

**Secret**: `{name}-token` in secret store (API key, sent as `x-goog-api-key`)

```toml
[[connections]]
name = "gemini"
type = "gemini"
# url defaults to https://generativelanguage.googleapis.com/v1beta
# Token stored as secret (key: "gemini-token")
```

**MCP tools exposed**:

| Tool | Description |
|------|-------------|
| `{name}_list_models` | List available models with capabilities. Use to discover model IDs before generating. |
| `{name}_generate` | Generate content (text/images). Parameters: `model` (required), `prompt` (required), `images` (optional, for editing), `response_modalities`, `aspect_ratio`, `image_size`, `output_dir`. |

### fal.ai

Async inference queue connector for [fal.ai](https://fal.ai) — video, image and other generative models (Seedance, Kling, Flux, etc.). Long-running jobs are submitted to a queue; callers poll for status and fetch the final result separately, so that a single MCP call never blocks on minute-long generations.

**Required fields**: `name`, `type`

**Optional fields**: `url` (default: `https://queue.fal.run`), `tunnel`, `instructions`

**Secret**: `{name}-token` in secret store (API key, sent as `Authorization: Key <token>`)

```toml
[[connections]]
name = "fal"
type = "fal-ai"
# url defaults to https://queue.fal.run
# Token stored as secret (key: "fal-token")
```

**MCP tools exposed**:

| Tool | Description |
|------|-------------|
| `{name}_submit` | Submit an async job to a fal.ai model. Parameters: `model` (required, e.g. `bytedance/seedance-2.0/text-to-video`), `input` (required, JSON string with model parameters). Returns `request_id`, `status_url`, `response_url`. |
| `{name}_status` | Check queue status. Parameters: `status_url` (required). Returns status (`IN_QUEUE`, `IN_PROGRESS`, `COMPLETED`), queue position, logs. |
| `{name}_result` | Fetch the result of a completed job. Parameters: `response_url` (required). Call only after status reports `COMPLETED`. |

Status and response URLs are validated against the configured host — unexpected hosts are rejected to prevent SSRF via manipulated API responses.

## Host Connections

### SSH

Commands and file copies on a remote host, with the credential held by mux. The agent gets exit codes, output and copied files; it never sees the private key — the same arrangement as a database connection, where the agent sees query results and not the password. Every operation is logged.

**Required fields**: `name`, `type`, `host`, `user`

**Optional fields**: `port` (default 22), `auth` (`key` default, or `agent`), `key_file`, `host_key`, `read_only`, `allow_commands`, `deny_commands`, `tunnel`, `instructions`

**Secrets**: `{name}-private-key` (the private key in PEM form, may be passphrase-protected), `{name}-private-key-passphrase` (when it is)

```toml
[[connections]]
name = "web01"
type = "ssh"
host = "web01.internal.example.com"
user = "deploy"
read_only = true
host_key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAI… web01"
deny_commands = ["journalctl --vacuum*"]
instructions = "Production web server. Logs live in /var/log/nginx; the app runs as the 'app' systemd unit."
# Private key stored as secret (key: "web01-private-key"), its passphrase as "web01-private-key-passphrase"
```

**Key sources** (`auth`):

- `key` (default) — mux holds the private key: the secret `{name}-private-key`, or the file named by `key_file`. An encrypted key stays encrypted at rest; mux decrypts it in memory with `{name}-private-key-passphrase`. Where the key and the passphrase sit in the same file store (a container without keychain or vault), the encryption buys little; it buys something when the passphrase sits in the keychain or vault and the key in a file.
- `agent` — mux signs through the ssh-agent of the user it runs as (`SSH_AUTH_SOCK`, a Unix socket). No key material enters mux; on a desktop this is the unlocked agent of the logged-in user. Not available in a container, and not on Windows, where the agent is a named pipe.

**Host keys** are verified on every connection; there is no insecure switch on this type. `host_key` pins one public key (authorized_keys or known_hosts line form) — the form a provisioning server uses when it knows its hosts. Without it, mux consults `known_hosts` in its config directory (`~/.config/mux/known_hosts`) and then `~/.ssh/known_hosts`, re-reading them at every connection attempt; lines the parser cannot read are skipped with a log line, as OpenSSH does. An unknown host fails with the exact line to add, and the next attempt sees it; a changed key fails as a mismatch. The key types a file already knows for the host are offered first in the handshake, as OpenSSH does — otherwise a host known by its Ed25519 key would present its ECDSA key and fail as a mismatch.

**Command policy.** `allow_commands` and `deny_commands` are lists of leading tokens: `cat` covers `cat /etc/hosts`; `systemctl status` covers `systemctl status nginx` and not `systemctl restart nginx`. Tokens take the wildcards `*` and `?` (`journalctl --vacuum*`). The program is matched as written — `cat` does not cover `/bin/cat`, and not `/tmp/x/cat` either; a connection that may run a full path lists it. Deny entries always win, and `shell=true` is refused as soon as either list exists. A read-only connection without `allow_commands` runs the built-in list — `ls cat head tail grep stat wc file df du free uptime ps uname id whoami date`, `systemctl status|is-active|list-units`, `journalctl`, `docker ps|logs|inspect`, `podman ps|logs|inspect` — minus `journalctl --vacuum*`, `--rotate`, `--flush`, `--relinquish-var` and `date -s*`, `date --set*`. Programs that run other programs (`env`, `nice`, `timeout`, `xargs`) are deliberately not on it. Setting `allow_commands` replaces the built-in list. A connection that is neither read-only nor has lists runs anything. The lists express the operator's intent and hold for every client; they are not a sandbox — `cat` as root reads every file, `tail -f` runs until the timeout, and on a connection that also has `upload`, an allow list is a convenience, not a confinement.

**MCP tools exposed**:

| Tool | Description |
|------|-------------|
| `{name}_exec` | Run one program. Parameters: `args` (required, the argument vector — program first), `cwd`, `stdin`, `timeout` (seconds; default 60, at most 1800), `output_file` (stdout to a blob — `"blob"`, capped at the per-blob size — or to a local file without a limit), `shell` (pass `args[0]` to the remote shell verbatim; only on a connection without `allow_commands`, without `deny_commands` and not read-only), `dry_run` (show the command line and the policy verdict, run nothing). Returns exit code, duration and sizes, then stdout and stderr — inline up to 64 KB / 16 KB with an explicit truncation note, or stdout in the blob or file. A non-zero exit is a result, not an error. On a timeout mux sends SIGKILL, closes the session and reports the partial output; OpenSSH 7.9+ without a forced command kills the program on that signal, older servers and forced-command sessions ignore it and may leave the program running. |
| `{name}_download` | Copy a remote file over SFTP. Parameters: `remote_path` (required), `output_file` (omitted or `"blob"`: the file becomes a [blob](blobs.md) the agent fetches from mux, refused up front when the remote size is over the per-blob cap; an absolute path writes it to mux's disk without a limit, never overwriting). Streamed; the content never passes through the conversation. |
| `{name}_upload` | Copy a file to the host over SFTP. Parameters: `file_path` (`blob:<id>` of a blob uploaded to mux, or an absolute local path), `remote_path` (required), `mode` (octal, default `0644`), `overwrite` (default false — an existing remote file is an error). Streamed; a failed copy removes what it created, and says so when it could not (connection gone); a blob is deleted once the upload succeeded. Absent when `read_only = true`. |

Transfers run under the same 30-minute budget as HTTP uploads. The connection is probed with a keepalive every 30 seconds while idle; a probe that goes unanswered while no data arrived for that long marks the connection dead, so a transfer slower than about 1 KB/s can be cut by it.

Arguments are sent as literals: an SSH exec request carries one string, so mux quotes every element of `args` for a POSIX shell and the remote shell splits it back into exactly that list. `cwd` becomes a `cd` in front of the command. `stdin` is written to the program and closed.

**Audit.** Each command and copy — and each refusal by the command rules of the connection — is an operation of its tool call in the activity journal and one record of component `ssh` in the mux log (`exec connection=<connection> target=<user@host:port> command="<command>" duration=120ms bytes=512 exit=0`). `GET /audit/ssh` on the loopback listener answers the newest operations first from the journal, across restarts (default 100, `?limit=` up to 500; `?connection=` filters). The endpoint is not on the TLS listener and does not answer cross-site requests from a browser. The command line is recorded as sent, up to 4 KB, with what mux recognizes as a credential replaced (`--password …`, `mysql -p…`, `Authorization: Bearer …`) — a secret passed in a form it does not recognize lands in the audit trail. The reason of a refusal and the text of an error are recorded up to 300 bytes. A call that is refused for its local path — a file in mux's own directories — is a refused call in the journal and has no SSH operation, since none was attempted. See [Observability](observability.md). With the default `[activity] arguments = "names"` neither the log nor the endpoint holds the command line or the text of an error or a refusal — only that a command ran, where, how long and how it ended; `arguments = "summary"` records them.

**Through a tunnel.** `tunnel = "bastion"` routes the SSH connection over a WireGuard or SSH tunnel like any other connection type.

## Passive Connections

Passive connections don't expose MCP tools. They provide credentials for external processes that communicate with the mux daemon through internal channels (not MCP).

### Git Credential

Provides HTTPS authentication for git operations (clone, pull, push). The `mux git-credential` subcommand implements the [git credential helper protocol](https://git-scm.com/docs/gitcredentials) and fetches tokens from the vault via a Unix domain socket (`~/.mux/credential.sock`).

**Required fields**: `name`, `type`, `host`, `user`

**Secret**: `{name}-token` in secret store (Personal Access Token)

```toml
[[connections]]
name = "gitlab"
type = "git"
host = "gitlab.com"
user = "oauth2"

[[connections]]
name = "github"
type = "git"
host = "github.com"
user = "x-access-token"
```

**Git configuration** (required on the host):

```ini
# ~/.gitconfig
[url "https://gitlab.com/"]
    insteadOf = git@gitlab.com:

[url "https://github.com/"]
    insteadOf = git@github.com:

[credential]
    helper = /path/to/mux git-credential
```

The `url.insteadOf` rules transparently rewrite SSH URLs to HTTPS. The credential helper is invoked by git when authentication is needed — it connects to the running mux daemon via Unix socket, retrieves the token from the vault, and outputs it in the git credential protocol format. Git consumes the token internally; it is not visible to calling processes.

**MCP tools exposed**: None. Git connections are visible in `connection_list` for discoverability but do not register tools. Agents should use git via the `Bash` tool, not through MCP.

**Security**: The Unix socket is restricted to the file owner (chmod 0600). The token is never exposed via HTTP endpoints or MCP tools. See the security architecture documentation for the full threat model.

## Built-in Tools

These tools are always available regardless of configured connections.

### get_datetime

Returns the current date and time in ISO 8601 format.

| Parameter | Description |
|-----------|-------------|
| `timezone_offset` | Optional UTC offset in hours (e.g. 1 for CET, 2 for CEST). Defaults to UTC. |

### Config Management Tools

These tools allow AI agents to inspect and modify the mux configuration at runtime.

| Tool | Description |
|------|-------------|
| `type_list` | List all available connection types with their required fields. |
| `connection_list` | List all connections and tunnels with type, source, and whether secrets are set. |
| `connection_add` | Add a new connection. Parameters: `name`, `type` (required), plus type-specific fields. |
| `connection_delete` | Delete a local connection together with the secrets stored for it — `{name}-password`, `{name}-token`, the ssh or bunq key and passphrase, the bunq API context, the OAuth tokens and client — so a connection added later under the same name does not inherit them. Its tools are removed at once, also for a connection registered at startup. Refused while the vault is locked (a locked vault cannot delete entries). Kept are keys that also belong to a remaining connection (the token of `foo-oauth` is spelled like the OAuth token of `foo`) and keys in the namespaces of tunnels, the vault and provisioning (`tunnel-…`, `vault-…`, `provisioning-…`). Provisioned connections cannot be deleted. |
| `secret_set` | Store a secret (vault or keychain, depending on configuration). Write-only. Parameters: `key`, `value` (required). A token its connection cannot use is refused: a private key that would be sent to the server, or a service account key mux cannot read. |
| `secret_check` | Check which secrets are set (true/false per key, never reveals values). Parameter: `connection` (optional filter). |
| `tunnel_add` | Add a new tunnel (WireGuard or SSH). Parameters: `name`, `type` (required), plus type-specific fields. |
| `tunnel_delete` | Delete a local tunnel. Provisioned tunnels cannot be deleted. Parameter: `name` (required). |
| `provisioning_set` | Set the remote provisioning endpoint. Parameter: `endpoint` (required). Token stored separately via `secret_set` with key `provisioning-token`. |

### Vault Tools

Available when the vault is enabled in configuration.

| Tool | Description |
|------|-------------|
| `vault_status` | Show vault state (uninitialized, sealed, unlocked), secret count, and inactivity timer. |
| `vault_init` | Initialize a new vault with a passphrase. Parameter: `passphrase` (required). |
| `vault_unlock` | Unlock the vault with a passphrase. Parameter: `passphrase` (required). |
| `vault_lock` | Lock the vault immediately. Wipes encryption key from memory. |
| `vault_migrate` | Migrate secrets from legacy stores (keychain, secrets.toml) into the vault. |
| `vault_ssh_status` | Show SSH key status (stored in vault, loaded in ssh-agent, fingerprint). |
| `vault_ssh_load` | Load SSH private key from vault into ssh-agent with a temporary lifetime. Parameter: `lifetime_secs` (optional, default: 120). |
