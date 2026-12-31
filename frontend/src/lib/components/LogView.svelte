<script lang="ts">
  import { onMount, onDestroy } from 'svelte'
  import { serverInfo } from '../stores'
  import { GetLog, OpenLogFolder } from '../api'
  import type { LogLine } from '../api'
  import LogRecord from './LogRecord.svelte'

  let lines = $state<LogLine[] | null>(null)
  let loadError = $state('')
  let level = $state('info')
  let search = $state('')
  let pollInterval: ReturnType<typeof setInterval>
  let requestSeq = 0

  // How many records one page holds. The filter searches these, not the file.
  const pageSize = 500

  async function load() {
    // A window nobody looks at need not read the log every few seconds.
    if (document.hidden) return
    const seq = ++requestSeq
    try {
      const result = await GetLog({ level, component: '', limit: pageSize })
      if (seq !== requestSeq) return
      lines = result
      loadError = ''
    } catch (e: any) {
      if (seq !== requestSeq) return
      loadError = e?.message ?? 'Loading the log failed'
    }
  }

  $effect(() => {
    void level
    load()
  })

  onMount(() => {
    pollInterval = setInterval(load, 3000)
    document.addEventListener('visibilitychange', load)
  })

  onDestroy(() => {
    clearInterval(pollInterval)
    document.removeEventListener('visibilitychange', load)
  })

  // Every whitespace-separated term must occur somewhere in the record.
  function matches(line: LogLine, query: string): boolean {
    const terms = query.toLowerCase().split(/\s+/).filter(Boolean)
    if (terms.length === 0) return true
    const haystack = (
      line.foreign ||
      [line.level, line.component, line.message, ...line.attrs.map((a) => `${a.key}=${a.value}`), `call=${line.call}`, `pid=${line.pid}`].join(' ')
    ).toLowerCase()
    return terms.every((term) => haystack.includes(term))
  }

  const shown = $derived(lines ? lines.filter((l) => matches(l, search)) : [])

  // Rows are keyed by what they are, so that records arriving at the top
  // leave the rows below — a reading position, a selection — where they are.
  // Two records can be the same to the last character; the second gets a
  // number.
  const keyed = $derived.by(() => {
    const seen = new Map<string, number>()
    return shown.map((line) => {
      const base = line.foreign
        ? `f|${line.foreign}`
        : `${line.time}|${line.pid}|${line.component}|${line.message}|${line.attrs.map((a) => a.value).join('|')}`
      const n = seen.get(base) ?? 0
      seen.set(base, n + 1)
      return { line, key: n === 0 ? base : `${base}#${n}` }
    })
  })

  async function openFolder() {
    try {
      await OpenLogFolder()
    } catch (e) {
      console.error('Failed to open log folder:', e)
    }
  }
</script>

<div class="section">
  <div class="section-header">
    <h2>Log</h2>
    <input class="filter-input" type="search" placeholder="Filter..." bind:value={search} aria-label="Filter the log" />
    <select bind:value={level} aria-label="Lowest level shown">
      <option value="debug">Debug and above</option>
      <option value="info">Info and above</option>
      <option value="warn">Warnings and errors</option>
      <option value="error">Errors</option>
    </select>
  </div>

  {#if loadError}
    <div class="empty error">{loadError}</div>
  {:else if !lines}
    <div class="empty">Loading...</div>
  {:else if shown.length === 0}
    <div class="empty">
      {lines.length === 0
        ? 'No records at this level.'
        : `None of the newest ${lines.length} records match "${search}".`}
    </div>
  {:else}
    <div class="log">
      {#each keyed as row (row.key)}
        <LogRecord line={row.line} />
      {/each}
    </div>
  {/if}

  <div class="footer">
    {#if $serverInfo?.logPath}
      Newest first, the last {lines?.length ?? 0} records of
      <span class="mono">{$serverInfo.logPath}</span>
      <button class="link" onclick={openFolder}>Open Folder</button>
      {#if lines && lines.length >= pageSize}
        <br />Older records, and a search through all of them: <span class="mono">mux logs</span> in a terminal.
      {/if}
    {:else}
      File logging is unavailable.
    {/if}
  </div>
</div>

<style>
  .section {
    margin-top: 16px;
  }

  .section-header {
    display: flex;
    align-items: center;
    gap: 10px;
    margin-bottom: 12px;
  }

  .section-header h2 {
    font-size: 15px;
    font-weight: 600;
    flex: 1;
  }

  .filter-input {
    width: 200px;
    font-size: 12px;
  }

  select {
    font-size: 12px;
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

  .log {
    border: 1px solid var(--border);
    border-radius: var(--radius);
    background: var(--bg-surface);
    padding: 6px 0;
  }

  .footer {
    margin-top: 10px;
    font-size: 11px;
    color: var(--text-secondary);
    overflow-wrap: anywhere;
  }

  .mono {
    font-family: var(--font-mono);
  }

  .link {
    border: none;
    background: none;
    padding: 0 0 0 6px;
    font-size: 11px;
    color: var(--accent-text);
  }

  .link:hover {
    background: none;
    text-decoration: underline;
  }
</style>
