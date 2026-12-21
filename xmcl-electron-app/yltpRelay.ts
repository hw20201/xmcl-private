export const yltpRelayChannels = {
  start: 'yltp-relay:start',
  stop: 'yltp-relay:stop',
  status: 'yltp-relay:status',
  forgetKey: 'yltp-relay:forget-key',
  state: 'yltp-relay:state',
} as const

export type YltpRole = 'client' | 'server'

export interface YltpRelayTarget {
  role: YltpRole
  /** Client: remote YLTP server DNS name or IP. */
  serverHost?: string
  /** Client: first UDP endpoint port before hopping. */
  serverPort?: number
  /** Client: local Minecraft TCP proxy port. */
  localPort?: number
  /** Client: remote UDP port-hop range. */
  portStart?: number
  portEnd?: number
  /** Client: local uplink cap in Mbps. */
  upMbps?: number
  /** Server: local UDP listen address, for example :39565. */
  listen?: string
  /** Server: TCP Minecraft endpoint reachable from this host. */
  target?: string
  /** Optional shared PSK. It is never returned in status. */
  key?: string
  /** Persist the key when OS secure storage is available. Defaults to true. */
  rememberKey?: boolean
}

export interface YltpRelayStatus {
  active: boolean
  connecting: boolean
  role?: YltpRole
  endpoint?: string
  localPort?: number
  tunnelActive?: boolean
  keySaved?: boolean
  keyStorageAvailable?: boolean
  error?: string
}
