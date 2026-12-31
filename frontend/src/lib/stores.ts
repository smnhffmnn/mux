import { writable } from 'svelte/store'
import type { PageData, ServerInfo } from './api'

export const pageData = writable<PageData | null>(null)
export const serverInfo = writable<ServerInfo | null>(null)
export const activeView = writable<'connections' | 'tunnels' | 'provisioning' | 'activity' | 'log' | 'about'>('connections')
// The connection the Activity view is narrowed to; '' shows all. A connection
// card sets it when its Activity button opens the view.
export const activityConnection = writable('')
export const loading = writable(false)
