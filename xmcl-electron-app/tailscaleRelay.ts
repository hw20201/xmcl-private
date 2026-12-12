export const tailscaleRelayChannels = {
  start: 'tailscale-relay:start',
  stop: 'tailscale-relay:stop',
  status: 'tailscale-relay:status',
  authRequired: 'tailscale-relay:auth-required',
  state: 'tailscale-relay:state',
  openAuth: 'tailscale-relay:open-auth',
  reset: 'tailscale-relay:reset',
} as const

export interface TailscaleRelayTarget {
  host: string
  port: number
  /** A one-time Tailscale auth key. It is never included in relay status. */
  authKey?: string
}

export interface TailscaleRelayStatus {
  active: boolean
  connecting: boolean
  host?: string
  port?: number
  localPort?: number
  authUrl?: string
  error?: string
}
