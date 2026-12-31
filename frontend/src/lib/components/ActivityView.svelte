<script lang="ts">
  import { onMount, onDestroy } from 'svelte'
  import { Events } from '@wailsio/runtime'
  import { pageData, activityConnection } from '../stores'
  import { GetActivity, GetActivityCall } from '../api'
  import type { ActivityCall, ActivityDetail, ActivityPage } from '../api'
  import { formatTime, formatTimeExact, formatDuration, formatBytes } from '../format'
  import LogRecord from './LogRecord.svelte'

  let page = $state<ActivityPage | null>(null)
  let loadError = $state('')
  let errorsOnly = $state(false)
  let writesOnly = $state(false)
  let openId = $state('')
  let detail = $state<ActivityDetail | null>(null)
  let detailLoading = $state(false)
  // Why the open call could not be read, when it could not.
  let detailError = $state('')
  // Advances once a second while calls are running, so their time counts up.
  let tick = $state(0)

  let unsubscribe: (() => void) | undefined
  let pollInterval: ReturnType<typeof setInterval>
  let tickInterval: ReturnType<typeof setInterval>
  // A request that is still on its way when the filters change must not
  // overwrite the answer to the newer one.
  let requestSeq = 0
  // How many ended calls one page holds.
  const pageSize = 200
  // What the open row said about its call when the detail below it was
  // loaded. When the row says something else, the detail is out of date.
  let detailState = ''

  function stateOf(call: ActivityCall | undefined): string {
    return call ? `${call.running}|${call.outcome}|${call.durationMs}|${call.upstreamErrors}` : ''
  }

  async function load() {
    // A window nobody looks at need not read the journal every few seconds.
    if (document.hidden) return
    const seq = ++requestSeq
    try {
      const result = await GetActivity({
        connection: $activityConnection,
        errors: errorsOnly,
        writes: writesOnly,
        limit: pageSize,
      })
      if (seq !== requestSeq) return
      page = result
      loadError = ''
      refreshDetail()
    } catch (e: any) {
      if (seq !== requestSeq) return
      loadError = e?.message ?? 'Loading activity failed'
    }
  }

  // The open call may have moved on since its detail was loaded: a running
  // call ends, an unfinished one gets its end. The detail follows the row.
  async function refreshDetail() {
    if (!openId || !page) return
    const id = openId
    const row = [...page.running, ...page.calls].find((c) => c.id === id)
    if (!row || stateOf(row) === detailState) return
    try {
      const d = await GetActivityCall(id)
      if (openId !== id) return
      detail = d
      detailError = d?.error ?? ''
      detailState = stateOf(row)
    } catch (e) {
      console.error('Failed to refresh call:', e)
    }
  }

  // The filters are part of the request: a change loads again.
  $effect(() => {
    void $activityConnection
    void errorsOnly
    void writesOnly
    load()
  })

  onMount(() => {
    // The instance says when one of its calls starts or ends. Calls of
    // other mux processes on this machine reach the journal without a
    // signal, so the list is also read every few seconds.
    unsubscribe = Events.On('activity:changed', () => load())
    pollInterval = setInterval(load, 5000)
    tickInterval = setInterval(() => (tick += 1), 1000)
    document.addEventListener('visibilitychange', load)
  })

  onDestroy(() => {
    unsubscribe?.()
    clearInterval(pollInterval)
    clearInterval(tickInterval)
    document.removeEventListener('visibilitychange', load)
  })

  async function toggle(call: ActivityCall) {
    if (openId === call.id) {
      openId = ''
      detail = null
      return
    }
    openId = call.id
    detail = null
    detailError = ''
    detailState = ''
    detailLoading = true
    try {
      const d = await GetActivityCall(call.id)
      if (openId === call.id) {
        detail = d
        detailError = d?.error ?? ''
        detailState = stateOf(call)
      }
    } catch (e) {
      console.error('Failed to load call:', e)
      // Not the same as a call that is gone: say that it could not be read.
      if (openId === call.id) detailError = String(e)
    } finally {
      if (openId === call.id) detailLoading = false
    }
  }

  function runningFor(call: ActivityCall): string {
    void tick
    return formatDuration(Math.max(0, Date.now() - new Date(call.time).getTime()))
  }

  function title(call: ActivityCall): string {
    return call.tool || call.name || 'request'
  }

  // What the row says about how the call went, in one or two words.
  function outcomeLabel(call: ActivityCall): string {
    if (call.running) return 'running'
    if (call.outcome === 'ok' && call.upstreamErrors > 0) return 'ok, with errors'
    if (call.outcome === 'unfinished') return 'no end recorded'
    return call.outcome
  }

  function outcomeClass(call: ActivityCall): string {
    if (call.running || call.outcome === 'unfinished') return 'pending'
    if (call.outcome === 'ok') return call.upstreamErrors > 0 ? 'warn' : 'ok'
    if (call.outcome === 'refused') return 'warn'
    return 'bad'
  }

  const connections = $derived($pageData ? $pageData.connections.map((c) => c.name) : [])
  const rows = $derived(page ? [...page.running, ...page.calls] : [])
  const filtered = $derived($activityConnection !== '' || errorsOnly || writesOnly)
</script>

<div class="section">
  <div class="section-header">
    <h2>Activity</h2>
    <label class="check">
      <input type="checkbox" bind:checked={errorsOnly} />
      Errors
    </label>
    <label class="check" title="Calls that may have changed something">
      <input type="checkbox" bind:checked={writesOnly} />
      Changes
    </label>
    <select bind:value={$activityConnection} aria-label="Connection">
      <option value="">All connections</option>
      {#each connections as name}
        <option value={name}>{name}</option>
      {/each}
    </select>
  </div>

  {#if loadError}
    <div class="empty error">{loadError}</div>
  {:else if !page}
    <div class="empty">Loading...</div>
  {:else if rows.length === 0}
    <div class="empty">
      {filtered ? 'No calls match these filters.' : 'No tool calls recorded yet. They appear here as agents use mux.'}
    </div>
  {:else}
    <div class="call-list">
      {#each rows as call (call.id)}
        <div class="call" class:open={openId === call.id}>
          <button class="call-row" aria-expanded={openId === call.id} onclick={() => toggle(call)}>
            <span class="dot {outcomeClass(call)}" class:pulse={call.running}></span>
            <span class="time">{formatTime(call.time)}</span>
            <span class="what">
              <span class="tool">{title(call)}</span>
              {#if call.access === 'write'}
                <span class="badge">changes</span>
              {:else if call.access === 'unknown' && call.tool}
                <span class="badge" title="The tool does not say whether it only reads">may change</span>
              {/if}
              {#if call.arguments}
                <span class="args">{call.arguments}</span>
              {/if}
            </span>
            <span class="duration">
              {call.running ? runningFor(call) : call.outcome === 'unfinished' ? '' : formatDuration(call.durationMs)}
            </span>
            <span class="outcome {outcomeClass(call)}">{outcomeLabel(call)}</span>
          </button>

          {#if openId === call.id}
            <div class="call-detail">
              {#if detailLoading}
                <div class="muted">Loading...</div>
              {:else if detailError}
                <div class="detail-error">The call could not be read: {detailError}</div>
              {:else if !detail}
                <div class="muted">This call is no longer in the journal.</div>
              {:else}
                <dl>
                  {#if detail.call.connection}
                    <dt>Connection</dt>
                    <dd>{detail.call.connection} <span class="muted">({detail.call.connectionType})</span></dd>
                  {/if}
                  {#if detail.call.client}
                    <dt>Client</dt>
                    <dd>{detail.call.client} <span class="muted">(as it names itself)</span></dd>
                  {/if}
                  {#if detail.call.tool}
                    <dt>Access</dt>
                    <dd>
                      {detail.call.access === 'write'
                        ? 'may change something'
                        : detail.call.access === 'read'
                          ? 'reads only'
                          : 'not declared by the tool'}
                    </dd>
                  {/if}
                  <dt>Started</dt>
                  <dd>{formatTimeExact(detail.call.time)}</dd>
                  {#if detail.call.refusal}
                    <dt>Refused</dt>
                    <dd>by a rule of the connection <span class="muted">({detail.call.refusal})</span></dd>
                  {/if}
                  {#if detail.call.error}
                    <dt>Error</dt>
                    <dd class="bad-text">{detail.call.error}</dd>
                  {/if}
                  {#if detail.hasResult}
                    <dt>Result</dt>
                    <dd>
                      {formatBytes(detail.resultBytes)}{detail.resultTruncated ? ', cut at a size limit' : ''}
                    </dd>
                  {/if}
                  <dt>Call ID</dt>
                  <dd class="mono">{detail.call.id}</dd>
                  <dt>Trace</dt>
                  <dd class="mono">
                    {detail.traceId}
                    {#if detail.parentSpanId}<span class="muted">continues {detail.parentSpanId} of the client</span>{/if}
                  </dd>
                  {#if detail.session}
                    <dt>Session</dt>
                    <dd class="mono">{detail.session}</dd>
                  {/if}
                  <dt>Process</dt>
                  <dd class="mono">{detail.pid}</dd>
                </dl>

                {#if detail.argumentsJson}
                  <h3>Arguments</h3>
                  <pre>{detail.argumentsJson}</pre>
                {/if}

                {#if detail.operations.length > 0}
                  <h3>Operations</h3>
                  <table>
                    <tbody>
                      {#each detail.operations as op}
                        <tr class:failed={op.failed}>
                          <td class="mono offset">+{formatDuration(op.offsetMs)}</td>
                          <td><span class="badge">{op.kind}</span></td>
                          <td class="mono">
                            {op.name}
                            {op.target}
                            {#if op.status}<span class="status">{op.status}</span>{/if}
                            {#if op.hasExit}<span class="status">exit {op.exitCode}</span>{/if}
                            {#if op.hasRows}<span class="muted">{op.rows} rows</span>{/if}
                            {#if op.bytes}<span class="muted">{formatBytes(op.bytes)}</span>{/if}
                            {#if op.stderrBytes}<span class="muted">{formatBytes(op.stderrBytes)} on stderr</span>{/if}
                            {#if op.unfinished}<span class="muted">not finished when the call ended</span>{/if}
                            {#if op.detail}<div class="op-detail">{op.detail}</div>{/if}
                            {#if op.refused}<div class="op-detail">refused ({op.refused})</div>{/if}
                            {#if op.error}<div class="op-detail bad-text">{op.error}</div>{/if}
                          </td>
                          <td class="mono duration">{op.durationMs ? formatDuration(op.durationMs) : ''}</td>
                        </tr>
                      {/each}
                    </tbody>
                  </table>
                  {#if detail.operationsDropped > 0}
                    <div class="muted">{detail.operationsDropped} more operations were not kept.</div>
                  {/if}
                {/if}

                {#if detail.logError}
                  <h3>Log</h3>
                  <div class="detail-error">The log could not be read: {detail.logError}</div>
                {:else if detail.log.length > 0}
                  <h3>Log</h3>
                  <div class="log">
                    {#each detail.log as line}
                      <LogRecord {line} />
                    {/each}
                  </div>
                {/if}
              {/if}
            </div>
          {/if}
        </div>
      {/each}
    </div>
  {/if}

  {#if page}
    <div class="footer">
      {#if page.journalPath}
        Journal: <span class="mono">{page.journalPath}</span>
      {:else}
        The journal file is not available; this list holds the calls since mux started.
      {/if}
      {#if page.calls.length >= pageSize}
        <br />The newest {pageSize} calls. Older ones: <span class="mono">mux activity</span> in a terminal.
      {/if}
      {#if page.export}
        <br />Exported to <span class="mono">{page.export}</span>
      {/if}
    </div>
  {/if}
</div>

<style>
  .section {
    margin-top: 16px;
  }

  .section-header {
    display: flex;
    align-items: center;
    gap: 12px;
    margin-bottom: 12px;
  }

  .section-header h2 {
    font-size: 15px;
    font-weight: 600;
    flex: 1;
  }

  .section-header select {
    font-size: 12px;
    max-width: 200px;
  }

  .check {
    display: flex;
    align-items: center;
    gap: 5px;
    font-size: 12px;
    color: var(--text-secondary);
    cursor: pointer;
  }

  /* The global rule takes the outline from every input; a checkbox has no
     border that could show the focus in its place. */
  .check input:focus-visible {
    outline: 2px solid var(--accent);
    outline-offset: 2px;
  }

  .empty {
    color: var(--text-secondary);
    padding: 24px;
    text-align: center;
    border: 1px dashed var(--border);
    border-radius: var(--radius);
  }

  .empty.error {
    color: var(--red-text);
    border-color: var(--red);
  }

  .call-list {
    display: flex;
    flex-direction: column;
    border: 1px solid var(--border);
    border-radius: var(--radius);
    background: var(--bg-surface);
    overflow: hidden;
  }

  .call + .call {
    border-top: 1px solid var(--border);
  }

  .call.open {
    background: var(--bg-inset);
  }

  .call-row {
    display: flex;
    align-items: center;
    gap: 10px;
    width: 100%;
    min-height: 32px;
    padding: 4px 12px;
    border: none;
    border-radius: 0;
    background: transparent;
    text-align: left;
    font-size: 12px;
  }

  .call-row:hover {
    background: var(--bg-surface-hover);
  }

  .call-row:active {
    transform: none;
  }

  .call-row:focus-visible {
    outline: 2px solid var(--accent);
    outline-offset: -2px;
  }

  .time,
  .duration {
    font-family: var(--font-mono);
    font-size: 11px;
    color: var(--text-secondary);
    flex-shrink: 0;
  }

  .duration {
    width: 78px;
    text-align: right;
  }

  .what {
    flex: 1;
    min-width: 0;
    height: 22px;
    display: flex;
    align-items: center;
    gap: 8px;
    overflow: hidden;
  }

  .tool {
    font-family: var(--font-mono);
    font-weight: 600;
    flex-shrink: 0;
    max-width: 60%;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .what .badge {
    flex-shrink: 0;
    align-self: center;
    line-height: 1.3;
    padding: 1px 5px;
  }

  .args {
    flex: 1 1 0;
    min-width: 0;
    font-family: var(--font-mono);
    font-size: 11px;
    color: var(--text-secondary);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .outcome {
    width: 108px;
    flex-shrink: 0;
    text-align: right;
    font-size: 11px;
    font-weight: 600;
  }

  .outcome.ok {
    color: var(--green-text);
  }
  .outcome.warn {
    color: var(--yellow-text);
  }
  .outcome.bad {
    color: var(--red-text);
  }
  .outcome.pending {
    color: var(--text-secondary);
  }

  .dot.ok {
    background: var(--green);
  }
  .dot.warn {
    background: var(--yellow);
  }
  .dot.bad {
    background: var(--red);
  }
  .dot.pending {
    background: var(--text-muted);
  }
  .dot.pulse {
    background: var(--accent);
    animation: pulse 1.2s ease-in-out infinite;
  }

  @keyframes pulse {
    50% {
      opacity: 0.3;
    }
  }

  @media (prefers-reduced-motion: reduce) {
    .dot.pulse {
      animation: none;
    }
  }

  .call-detail {
    padding: 4px 14px 14px 30px;
    font-size: 12px;
  }

  dl {
    display: grid;
    grid-template-columns: 90px 1fr;
    gap: 3px 12px;
    margin: 4px 0 0;
  }

  dt {
    color: var(--text-secondary);
  }

  dd {
    margin: 0;
    min-width: 0;
    overflow-wrap: anywhere;
  }

  h3 {
    font-size: 11px;
    font-weight: 600;
    text-transform: uppercase;
    letter-spacing: 0.5px;
    color: var(--text-secondary);
    margin: 14px 0 6px;
  }

  pre {
    margin: 0;
    padding: 8px 10px;
    font-family: var(--font-mono);
    font-size: 11px;
    background: var(--bg-surface);
    border: 1px solid var(--border);
    border-radius: 6px;
    white-space: pre-wrap;
    overflow-wrap: anywhere;
    max-height: 240px;
    overflow-y: auto;
  }

  table {
    width: 100%;
    border-collapse: collapse;
  }

  td {
    padding: 3px 8px 3px 0;
    vertical-align: top;
    font-size: 11px;
  }

  td.offset,
  td.duration {
    white-space: nowrap;
    color: var(--text-secondary);
    width: 1%;
  }

  tr.failed td {
    color: var(--red-text);
  }

  .status {
    font-weight: 600;
    margin-left: 4px;
  }

  .op-detail {
    color: var(--text-secondary);
    overflow-wrap: anywhere;
  }

  .log {
    background: var(--bg-surface);
    border: 1px solid var(--border);
    border-radius: 6px;
    padding: 4px 0;
  }

  .mono {
    font-family: var(--font-mono);
    font-size: 11px;
  }

  .detail-error {
    color: var(--red-text);
  }

  .muted {
    color: var(--text-secondary);
  }

  .bad-text {
    color: var(--red-text);
  }

  .footer {
    margin-top: 10px;
    font-size: 11px;
    color: var(--text-secondary);
    overflow-wrap: anywhere;
  }
</style>
