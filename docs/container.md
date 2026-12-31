# Running mux in a container

The image contains the binary and nothing else — no `config.toml`, no secrets,
no connection definitions. Everything arrives at runtime, so the same image
serves any number of unrelated instances.

```bash
docker build -t mux:dev .
docker run -d --name mux \
  -e MUX_PROVISIONING_ENDPOINT=https://example.com/api/mux/provision \
  -e MUX_PROVISIONING_TOKEN=... \
  mux:dev
```

## No network privileges

mux carries gvisor-netstack and wireguard-go and does WireGuard in userspace.
The container needs no `NET_ADMIN` and no `/dev/net/tun`, and runs as
`nonroot`.

## Configuration

Three ways in, in the order worth reaching for:

**Provisioning** — mux fetches its tunnels and connections from a provisioning
endpoint at startup. The container then holds exactly one secret, the
provisioning token, and pulls the rest itself:

```
MUX_PROVISIONING_ENDPOINT=https://example.com/api/mux/provision
MUX_PROVISIONING_TOKEN=...
MUX_INSTANCE_ID=office-pc-container
```

`MUX_INSTANCE_ID` names this installation towards the provisioning server
(see [Instance identity](provisioning.md#instance-identity)). Set it in a
container: the generated `instance` file lives in the config directory, which
only survives a rebuild when `/config/mux` is mounted — and a mounted host
directory would hand the container the host's identity instead of its own.
Without it a provisioning server that hands out per-instance tunnel
credentials sees a new installation after every rebuild, named after the
container ID. Pick a stable, lowercase name per container.

**Mount** — for anything not delivered by provisioning, mount a config
directory at **`/config/mux`**. mux resolves its config directory as
`$XDG_CONFIG_HOME/mux`, and the image sets `XDG_CONFIG_HOME=/config`, so the
mount point maps one-to-one onto `~/.config/mux` on a host:

```bash
docker run -v ~/.config/mux:/config/mux mux:dev
```

Mounting `/config` instead fails silently: mux finds no `config.toml` there and
starts with defaults, logging nothing that points at the mount.

Secrets in a mounted `secrets.toml` work as they do on a host. There is no
keychain in the container — the keyring probe fails immediately
(`dbus-launch: executable file not found`) and mux uses the file store.

Mount it read-write. The config-management MCP tools (`connection_add`,
`secret_set`, …) write `config.toml` and `secrets.toml`.

The log and the activity journal live outside the config directory, in
`/state/mux/` (`XDG_STATE_HOME=/state`): `mux.log` and `activity.jsonl`, see
[Observability](observability.md). The log records also go to stderr and
`docker logs` — as text, or as JSON with `MUX_LOG_FORMAT=json` — including one
line per tool call. The journal itself is a file only: mount `/state/mux` to
keep it across container restarts, and for `mux activity` and
`GET /audit/ssh` to reach back before the last start. Without a writable state
directory mux keeps the last 500 calls in memory and says so in the log.

**Environment** — individual settings and secrets (`MUX_PORT`, and the
per-connection variables listed in `config.example.toml`). Fine for single
values, unsuited to structured connection definitions.

**Files** do not come through the mount. The agent's disk is not the container's, so a path in `file_path`, `env_file` or the Supabase `path` names nothing here; mux answers `file_path not found: … (resolved on the machine running mux)`. The way in and out is the blob store on the loopback listener (`POST /blob`, `GET /blob/{id}`, see [blobs.md](blobs.md)): the agent uploads a file or an archive and passes `blob:<id>`, and a tool that produces a file answers with a blob the agent fetches. The store lives under `/state/mux/blobs/<pid>`, so it sits on the state volume next to the log; each process empties its own directory when it starts and removes it when it stops normally, and a start reaps the directories of processes that are gone. Do not mount the agent's directories into the container to work around this — a gateway that reads other people's disks is the shape this store exists to avoid.

**SSH connections** in the container authenticate with a stored key only — there is no ssh-agent, so `auth = "agent"` fails at registration and the connection reports as unregistered in `/health`. Host keys come from `hostKey` on the provisioned connection or from `/config/mux/known_hosts` on the mount (`~/.ssh/known_hosts` of the `nonroot` user does not exist). `GET /audit/ssh` lists what the connections ran; it is on the loopback listener like `/health`.

There is no vault in the container. The vault unlocks interactively
(passphrase or WebAuthn) and nothing in a headless container can answer that
prompt; in exclusive mode a sealed vault refuses every secret read. Leave
`[vault] enabled` off here and let secrets come from provisioning or the
mounted `secrets.toml`.

OAuth connections are authorized from a browser, as on a host: `GET
/oauth/start?connection=<name>` on the loopback listener sends it to the
provider, the provider sends it back to `/oauth/callback` on the same
listener, the token is written to the secret store — the mounted
`secrets.toml` here — and the connection mounts without a restart. Until then
`/health` reports it as `awaiting oauth login`. The listener is loopback-only
(see below), so the browser's `localhost:7700` has to end up inside the
container's network namespace; a published port does not get it there.

## Health

`GET /health` answers the question a port check cannot: is this instance
serving what it was configured to serve?

The failure it exists for is silent. When mux starts before DNS is up — routine
for a container that boots alongside its network — the provisioning fetch
fails, mux logs it and carries on. The port answers, `/mcp` answers, and the
provisioned connections are simply missing.

```json
{
  "status": "degraded",
  "version": "0.0.0-dev",
  "uptimeSeconds": 6,
  "provisioning": [
    { "name": "default", "url": "https://…", "delivered": false, "tunnels": 0, "connections": 0 }
  ],
  "tunnels": [],
  "connections": [],
  "problems": ["provisioning endpoint \"default\" has not delivered a config"]
}
```

`status` is `ok` or `degraded`; degraded answers with HTTP 503. An instance is
degraded when a configured provisioning endpoint has not delivered, a
configured tunnel is down, or an enabled connection has no registered tools.

The image declares a `HEALTHCHECK` that runs the binary against its own
endpoint (`mux --health-check`), because distroless has no shell and no curl.
It exits 0 on `ok` and 1 on anything else, printing the problems to stderr.
That makes `depends_on: condition: service_healthy` mean what it should:

```yaml
services:
  mux:
    image: mux:dev
    environment:
      MUX_PROVISIONING_ENDPOINT: https://example.com/api/mux/provision
      MUX_PROVISIONING_TOKEN: ${MUX_PROVISIONING_TOKEN}

  app:
    image: your-app
    depends_on:
      mux:
        condition: service_healthy
```

`start-period` is 60s, which covers provisioning and tunnel setup on a cold
start. Raise it if your tunnels are slow to come up.

## Known limitation: the MCP endpoint is loopback-only

The compose example above will not work yet for an app that talks to mux over
the network. mux binds its plain HTTP listener to `127.0.0.1` — deliberately,
because `/mcp` has no authentication of its own and the loopback bind is what
keeps it private. In a container that means the container's own loopback: the
health check reaches it, a sibling service does not.

Verified: a sibling container on the same network gets `connection refused`,
while `mux --health-check` inside the container succeeds.

Until mux can bind elsewhere, a co-located app has to share the network
namespace rather than address mux by service name:

```yaml
services:
  mux:
    image: mux:dev
  app:
    image: your-app
    network_mode: "service:mux"    # mux is reachable at 127.0.0.1:7700
    depends_on:
      mux:
        condition: service_healthy
```

This works, at the cost of one shared network namespace: the two services
cannot both bind the same port, and neither addresses the other by name.
