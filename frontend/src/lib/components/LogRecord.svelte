<script lang="ts">
  import type { LogLine } from '../api'
  import { formatTime } from '../format'

  let { line }: { line: LogLine } = $props()

  const levelClass = $derived(
    line.level.startsWith('ERROR') ? 'error' : line.level.startsWith('WARN') ? 'warn' : line.level.startsWith('DEBUG') ? 'debug' : 'info'
  )
</script>

{#if line.foreign}
  <!-- A line of the file that is not a record: text written by an older version of mux. -->
  <div class="record foreign">{line.foreign}</div>
{:else}
  <div class="record">
    <span class="time">{formatTime(line.time)}</span>
    <span class="level {levelClass}">{line.level}</span>
    <span class="component">{line.component}</span>
    <span class="message">{line.message}</span>
    {#each line.attrs as attr}
      <span class="attr"><span class="key">{attr.key}=</span>{attr.value}</span>
    {/each}
  </div>
{/if}

<style>
  .record {
    font-family: var(--font-mono);
    font-size: 11px;
    line-height: 1.5;
    padding: 1px 10px;
    overflow-wrap: anywhere;
  }

  .record.foreign {
    color: var(--text-secondary);
  }

  .time {
    color: var(--text-secondary);
    margin-right: 6px;
  }

  .level {
    display: inline-block;
    width: 44px;
    font-weight: 600;
  }

  .level.error {
    color: var(--red-text);
  }
  .level.warn {
    color: var(--yellow-text);
  }
  .level.info,
  .level.debug {
    color: var(--text-secondary);
  }
  .level.debug {
    font-weight: 400;
  }

  .component {
    color: var(--accent-text);
    margin-right: 6px;
  }

  .attr {
    color: var(--text-secondary);
    margin-left: 8px;
  }

  .key {
    font-weight: 500;
  }
</style>
