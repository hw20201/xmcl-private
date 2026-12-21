declare module '*.webp' {
  const value: string
  export default value
}

declare module 'grid-layout-plus' {
  export const GridLayout: import('vue').Component<any, any, any, { size: number; remain: number }>
  export const GridItem: import('vue').Component<any, any, any, { w: number }>
}

declare module '@/assets/locales/index.json' {
  type Locale = {
    [range: string]: string
  }
  const locale: Locale
  export = locale
}

declare namespace JSX {
  interface IntrinsicAttributes {
    class?: any
    style?: any
  }
}

declare module '*.png' {
  const value: string
  export default value
}
declare module '*.svg' {
  const value: string
  export default value
}

interface File {
  /**
   * The real path to the file on the users filesystem
   */
  path: string
}

declare const multiplayerNetworkDiagnostics: import('@xmcl/runtime-api').NetworkDiagnostics

declare const tailscaleRelay: {
  start(target: { host: string; port: number; authKey?: string }): Promise<{
    active: boolean
    connecting: boolean
    host?: string
    port?: number
    localPort?: number
    authUrl?: string
    error?: string
  }>
  stop(): Promise<void>
  openAuth(): Promise<boolean>
  reset(): Promise<{
    active: boolean
    connecting: boolean
    host?: string
    port?: number
    localPort?: number
    authUrl?: string
    error?: string
  }>
  status(): Promise<{
    active: boolean
    connecting: boolean
    host?: string
    port?: number
    localPort?: number
    authUrl?: string
    error?: string
  }>
  onAuthRequired(listener: (url: string) => void): () => void
  onState(listener: (status: {
    active: boolean
    connecting: boolean
    host?: string
    port?: number
    localPort?: number
    authUrl?: string
    error?: string
  }) => void): () => void
}

declare const yltpRelay: {
  start(target: {
    role: 'client' | 'server'
    serverHost?: string
    serverPort?: number
    localPort?: number
    portStart?: number
    portEnd?: number
    upMbps?: number
    listen?: string
    target?: string
    key?: string
    rememberKey?: boolean
  }): Promise<{
    active: boolean
    connecting: boolean
    role?: 'client' | 'server'
    endpoint?: string
    localPort?: number
    tunnelActive?: boolean
    keySaved?: boolean
    keyStorageAvailable?: boolean
    error?: string
  }>
  stop(): Promise<void>
  status(): Promise<{
    active: boolean
    connecting: boolean
    role?: 'client' | 'server'
    endpoint?: string
    localPort?: number
    tunnelActive?: boolean
    keySaved?: boolean
    keyStorageAvailable?: boolean
    error?: string
  }>
  forgetKey(): Promise<void>
  onState(listener: (status: {
    active: boolean
    connecting: boolean
    role?: 'client' | 'server'
    endpoint?: string
    localPort?: number
    tunnelActive?: boolean
    keySaved?: boolean
    keyStorageAvailable?: boolean
    error?: string
  }) => void): () => void
}
