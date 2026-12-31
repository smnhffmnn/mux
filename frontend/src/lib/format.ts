// How the Activity and Log views render times, durations and sizes.

const sameDay = (a: Date, b: Date) =>
  a.getFullYear() === b.getFullYear() && a.getMonth() === b.getMonth() && a.getDate() === b.getDate()

const pad = (n: number, width = 2) => String(n).padStart(width, '0')

// Time of day for today, date and time for anything older, with the year
// for anything from another one.
export function formatTime(iso: string, now = new Date()): string {
  const t = new Date(iso)
  if (isNaN(t.getTime())) return ''
  const clock = `${pad(t.getHours())}:${pad(t.getMinutes())}:${pad(t.getSeconds())}`
  if (sameDay(t, now)) return clock
  const day = `${pad(t.getMonth() + 1)}-${pad(t.getDate())}`
  return t.getFullYear() === now.getFullYear() ? `${day} ${clock}` : `${t.getFullYear()}-${day} ${clock}`
}

export function formatTimeExact(iso: string): string {
  const t = new Date(iso)
  if (isNaN(t.getTime())) return ''
  return `${t.getFullYear()}-${pad(t.getMonth() + 1)}-${pad(t.getDate())} ` +
    `${pad(t.getHours())}:${pad(t.getMinutes())}:${pad(t.getSeconds())}.${pad(t.getMilliseconds(), 3)}`
}

// Each unit is rounded first and split afterwards, so that no value reads
// "60.0 s" or "1 min 60 s".
export function formatDuration(ms: number): string {
  if (ms < 1000) return `${Math.round(ms)} ms`
  const tenths = Math.round(ms / 100)
  if (tenths < 600) return `${(tenths / 10).toFixed(1)} s`
  const seconds = Math.round(ms / 1000)
  if (seconds < 3600) return `${Math.floor(seconds / 60)} min ${seconds % 60} s`
  const minutes = Math.round(ms / 60_000)
  return `${Math.floor(minutes / 60)} h ${minutes % 60} min`
}

export function formatBytes(n: number): string {
  if (n < 1024) return `${n} B`
  const kb = Math.round((n / 1024) * 10) / 10
  if (kb < 1024) return `${kb.toFixed(1)} KB`
  return `${(n / (1024 * 1024)).toFixed(1)} MB`
}
