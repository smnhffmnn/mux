# HTTP API

## Prerequisites

- A reachable HTTP API with a known base URL.
- Optional: an API token for authentication.
- For a Google API: a service account with a JSON key, the API enabled in its Google Cloud project, and the account's address added as a user in the product (e.g. in the Search Console property).

## Fields

| Field | Description |
|------|-------------|
| Base URL | Base URL of the API (e.g. `https://api.example.com`). |
| API Token (optional) | Bearer token for authentication, or — required for `google-service-account` — the full contents of the service account's JSON key file. Stored in the Keychain. |
| Token Scheme (optional) | `bearer` (default), `basic` (the token is the Basic username) or `google-service-account` (mux signs in with the JSON key and sends the access token it gets). |
| Scopes | Required for `google-service-account`: the OAuth scopes of the API, separated by spaces, e.g. `https://www.googleapis.com/auth/webmasters.readonly`. |
| Basic Suffix (optional) | Fixed password component for `basic`, e.g. `token`. |
| Token Header (optional) | Name of the authorization header. Default: `Authorization: Bearer`. Change if the API expects a different header. |
| Headers (optional) | Extra headers sent with every request, one `Name: Value` per line — e.g. API version headers like `Notion-Version: 2022-06-28`. The token header wins over a custom header of the same name. |
| Accept any TLS certificate (insecure) | Off by default. Only for an internal host whose certificate this machine cannot verify — whoever can answer in its place then receives the token. Adding the host's CA to the system's trust store is the better way. |

## After creating

Click **Test** to verify reachability. mux sends a GET request to the base URL. For a Google service account it signs in first; a status like `HTTP 404` then still means that the sign-in worked, because most Google APIs have nothing at their base URL.

## Notes

- The HTTP type provides generic API tools (GET, POST, etc.) — the API does not need MCP support.
- For MCP servers, use the **MCP Proxy (generic)** type instead.
- The `request` tool can upload a file as multipart/form-data (`file_path` + `form_fields`): `blob:<id>` of a blob uploaded to mux (`POST /blob`), or a local path where you and mux share a disk. `output_file = "blob"` receives a response as a blob.
