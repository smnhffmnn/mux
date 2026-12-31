// Thin wrapper around auto-generated Wails v3 bindings.

import {
  GetPageData as _GetPageData,
  GetServerInfo as _GetServerInfo,
  GetConnectionTypes as _GetConnectionTypes,
  GetConnection as _GetConnection,
  AddConnection as _AddConnection,
  SaveConnection as _SaveConnection,
  DeleteConnection as _DeleteConnection,
  TestConnection as _TestConnection,
  AddTunnel as _AddTunnel,
  SaveTunnel as _SaveTunnel,
  DeleteTunnel as _DeleteTunnel,
  SetupProvisioning as _SetupProvisioning,
  SyncProvisioning as _SyncProvisioning,
  SelfUpdate as _SelfUpdate,
  StartOAuth as _StartOAuth,
  GetOAuthStatus as _GetOAuthStatus,
  StartDeviceAuth as _StartDeviceAuth,
  GetDeviceAuthStatus as _GetDeviceAuthStatus,
  GetSetupDoc as _GetSetupDoc,
  OpenLogFolder as _OpenLogFolder,
  GetActivity as _GetActivity,
  GetActivityCall as _GetActivityCall,
  GetLog as _GetLog,
} from '../../bindings/github.com/smnhffmnn/mux/app.js'

// Re-export types for convenience
export interface ServerInfo {
  version: string
  uptime: string
  port: number
  buildTime: string
  canSelfUpdate: boolean
  logPath: string // empty when file logging is unavailable
}

export interface ProvisioningEndpointInfo {
  name: string          // empty string for the legacy/default endpoint
  endpoint: string
  tokenSet: boolean
  tunnels: number
  connections: number
}

export interface ProvisioningInfo {
  configured: boolean
  endpoints: ProvisioningEndpointInfo[]
  tunnels: number       // aggregate across all endpoints
  connections: number   // aggregate across all endpoints
  resultMessage?: string
  resultSuccess?: boolean
}

export interface TunnelInfo {
  name: string
  type: string                  // "wireguard" or "ssh"
  peerEndpoint?: string
  tunnelAddress?: string
  peerPublicKey?: string
  allowedIPs?: string
  dns?: string
  mtu?: number
  keepAlive?: number
  host?: string
  port?: number
  user?: string
  auth?: string                 // SSH: "key" or "agent"
  keyFile?: string
  insecureHostKey?: boolean
  source: string                // "local" or "provisioning"
  connected: boolean
  privateKeySet: boolean
  passphraseSet?: boolean
  presharedKeySet?: boolean
}

export interface SaveTunnelRequest {
  peerPublicKey?: string
  peerEndpoint?: string
  allowedIPs?: string
  tunnelAddress?: string
  dns?: string
  mtu?: string
  keepAlive?: string
  privateKey?: string
  presharedKey?: string
  host?: string
  port?: string
  user?: string
  auth?: string
  keyFile?: string
  passphrase?: string
  insecureHostKey?: boolean
}

export interface FieldInfo {
  key: string
  label: string
  value: string
  placeholder: string
  secret: boolean
  small: boolean
  multiline: boolean
  checkbox: boolean
  secretStored: boolean
}

export interface ConnInfo {
  name: string
  type: string
  typeLabel: string
  configured: boolean
  source: string
  tunnel: string
  summary: string
  isProxy: boolean
  isOAuth: boolean
  oauthOK: boolean
  isProvisioned: boolean
  isDeviceAuth: boolean
  deviceAuthOK: boolean
  readOnly: boolean
  instructions: string
  fields: FieldInfo[]
}

export interface TypeListEntry {
  type: string
  label: string
}

export interface PageData {
  server: ServerInfo
  provisioning: ProvisioningInfo
  tunnels: TunnelInfo[]
  connections: ConnInfo[]
  types: TypeListEntry[]
}

export interface TestResult {
  connection: string
  connected: boolean
  message: string
  latency?: string
}

export interface UpdateResult {
  success: boolean
  message: string
}

export interface OAuthStartResult {
  authURL: string
}

export interface OAuthStatus {
  authorized: boolean
  message: string
}

export interface DeviceAuthStart {
  userCode: string
  verificationURI: string
}

export interface DeviceAuthStatus {
  completed: boolean
  message: string
}

export interface SaveConnectionRequest {
  host?: string
  port?: string
  user?: string
  password?: string
  database?: string
  url?: string
  token?: string
  clientId?: string
  scopes?: string
  tunnel?: string
  instructions?: string
  tokenHeader?: string
  tokenScheme?: string
  basicSuffix?: string
  headers?: string
  // http (the checkbox is always sent)
  insecureSkipVerify?: boolean
  protectedFields?: string
  setOnceFields?: string
  // ssh
  auth?: string
  keyFile?: string
  hostKey?: string
  allowCommands?: string
  denyCommands?: string
  privateKey?: string
  passphrase?: string
  // imap: sending over SMTP
  smtpHost?: string
  smtpPort?: string
  fromName?: string
  allowSend?: boolean
  smtpSavesSent?: boolean
  // supabase
  projectRef?: string
  // hetzner-cloud (the checkbox is always sent; protectedResources is newline-separated)
  allowLifecycle?: boolean
  protectedResources?: string
  // nylas (fromName and allowSend are shared with imap)
  region?: string
  grantId?: string
}

// API functions
export const GetPageData = _GetPageData as () => Promise<PageData>
export const GetServerInfo = _GetServerInfo as () => Promise<ServerInfo>
export const GetConnectionTypes = _GetConnectionTypes as () => Promise<TypeListEntry[]>
export const GetConnection = _GetConnection as (name: string) => Promise<ConnInfo | null>
export const AddConnection = _AddConnection as (name: string, type: string) => Promise<ConnInfo>
export const SaveConnection = _SaveConnection as (name: string, fields: SaveConnectionRequest) => Promise<ConnInfo>
export const DeleteConnection = _DeleteConnection as (name: string) => Promise<void>
export const TestConnection = _TestConnection as (name: string) => Promise<TestResult>
export const AddTunnel = _AddTunnel as (name: string, type: string) => Promise<TunnelInfo>
export const SaveTunnel = _SaveTunnel as (name: string, fields: SaveTunnelRequest) => Promise<TunnelInfo>
export const DeleteTunnel = _DeleteTunnel as (name: string) => Promise<void>
export const SetupProvisioning = _SetupProvisioning as (endpoint: string, token: string) => Promise<ProvisioningInfo>
export const SyncProvisioning = _SyncProvisioning as () => Promise<PageData>
export const SelfUpdate = _SelfUpdate as () => Promise<UpdateResult>
export const StartOAuth = _StartOAuth as (name: string) => Promise<OAuthStartResult>
export const GetOAuthStatus = _GetOAuthStatus as (name: string) => Promise<OAuthStatus>
export const StartDeviceAuth = _StartDeviceAuth as (name: string) => Promise<DeviceAuthStart>
export const GetDeviceAuthStatus = _GetDeviceAuthStatus as (name: string) => Promise<DeviceAuthStatus>
export const GetSetupDoc = _GetSetupDoc as (typ: string) => Promise<string>
export const OpenLogFolder = _OpenLogFolder as () => Promise<void>

// Activity and log

export interface ActivityQuery {
  connection: string
  errors: boolean
  writes: boolean
  limit: number
}

export interface ActivityCall {
  id: string
  time: string
  tool: string
  connection: string
  connectionType: string
  access: string
  client: string
  outcome: string
  refusal: string
  error: string
  durationMs: number
  running: boolean
  arguments: string
  upstreamErrors: number
  origin: string
  name: string
}

export interface ActivityPage {
  running: ActivityCall[]
  calls: ActivityCall[]
  journalPath: string
  export: string
}

export interface ActivityOperation {
  kind: string
  name: string
  target: string
  detail: string
  error: string
  refused: string
  offsetMs: number
  durationMs: number
  status: number
  hasExit: boolean
  exitCode: number
  bytes: number
  stderrBytes: number
  hasRows: boolean
  rows: number
  failed: boolean
  unfinished: boolean
}

export interface LogAttr {
  key: string
  value: string
}

export interface LogLine {
  time: string
  level: string
  component: string
  message: string
  attrs: LogAttr[]
  call: string
  pid: number
  foreign: string
}

export interface ActivityDetail {
  call: ActivityCall
  argumentsJson: string
  hasResult: boolean
  resultBytes: number
  resultTruncated: boolean
  traceId: string
  parentSpanId: string
  session: string
  pid: number
  operations: ActivityOperation[]
  operationsDropped: number
  log: LogLine[]
  // Why the call could not be read; everything else is empty then.
  error: string
  // Why its log records could not be read.
  logError: string
}

export interface LogQuery {
  level: string
  component: string
  limit: number
}

export const GetActivity = _GetActivity as (q: ActivityQuery) => Promise<ActivityPage>
export const GetActivityCall = _GetActivityCall as (id: string) => Promise<ActivityDetail | null>
export const GetLog = _GetLog as (q: LogQuery) => Promise<LogLine[]>
