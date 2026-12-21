import { createGlobalState, useLocalStorage } from '@vueuse/core'

type Server = { host: string; port?: number }

// Match the built-in relay's target range. The main process validates again.
export function isTailscaleHost(host: string) {
  if (!host || host.length > 253) return false
  if (/^100\.\d+\.\d+\.\d+$/.test(host)) {
    const parts = host.split('.')
    return Number(parts[1]) >= 64 && Number(parts[1]) <= 127 &&
      parts.every(part => String(Number(part)) === part && Number(part) <= 255)
  }
  if (/^fd7a:115c:a1e0:/i.test(host)) {
    const halves = host.toLowerCase().split('::')
    if (halves.length > 2) return false
    const left = halves[0] ? halves[0].split(':') : []
    const right = halves.length === 2 && halves[1] ? halves[1].split(':') : []
    if ([...left, ...right].some(part => !/^[\da-f]{1,4}$/.test(part))) return false
    const missing = 8 - left.length - right.length
    if (halves.length === 1 ? missing !== 0 : missing < 1) return false
    const groups = [...left, ...Array(missing).fill('0'), ...right]
    return groups.length === 8 && groups[0] === 'fd7a' && groups[1] === '115c' && groups[2] === 'a1e0'
  }
  const domain = host.replace(/\.$/, '')
  return domain.toLowerCase().endsWith('.ts.net') && domain.split('.').every(label =>
    /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/i.test(label))
}

// Minecraft's servers.dat has no route field. Keep just the endpoint preference
// locally, separate from the TS identity, auth key and ephemeral loopback port.
function routeKey(path: string, server: Server) {
  return JSON.stringify([path, server.host.toLowerCase(), server.port ?? 25565])
}

export const useServerRoutes = createGlobalState(() => {
  const routes = useLocalStorage<Record<string, true>>('privateServerRoutes', {}, { writeDefaults: false })
  function isPrivate(path: string, server: Server) {
    return routes.value[routeKey(path, server)] === true
  }
  function setPrivate(path: string, server: Server, enabled: boolean) {
    const key = routeKey(path, server)
    if (enabled) routes.value[key] = true
    else delete routes.value[key]
  }
  return { isPrivate, setPrivate }
})

export const relayApi = typeof tailscaleRelay === 'undefined' ? undefined : tailscaleRelay

export class PrivateRouteError extends Error {
  constructor(readonly code: 'identity_active' | 'route_active') {
    super(code)
    this.name = 'PrivateRouteError'
  }
}

// Never pass the original private target to Java, even if the helper is absent
// or a cancelled attempt returns an incomplete status.
export async function connectPrivateServer(server: Server, key = '', signal?: AbortSignal) {
  if (!relayApi) throw new Error('Tailscale is unavailable')
  signal?.throwIfAborted()
  // The main process owns a single relay. Never disrupt another server's live
  // connection or pretend a new auth key replaces its persisted identity.
  const existing = await relayApi.status()
  signal?.throwIfAborted()
  const port = server.port ?? 25565
  if (existing.active) {
    const sameRoute = existing.host?.toLowerCase() === server.host.toLowerCase() && existing.port === port
    if (!sameRoute) throw new PrivateRouteError('route_active')
    if (key.trim()) throw new PrivateRouteError('identity_active')
  }
  const stop = () => { void relayApi?.stop().catch(() => undefined) }
  if (!existing.active) signal?.addEventListener('abort', stop, { once: true })
  try {
    key = key.trim()
    // The controller compares the host literally, even for DNS names.
    const host = existing.active && existing.host ? existing.host : server.host
    const pending = relayApi.start({ host, port, ...(key ? { authKey: key } : {}) })
    key = ''
    const { active, connecting, localPort } = await pending
    signal?.throwIfAborted()
    if (!active || connecting || !localPort || !Number.isInteger(localPort) || localPort < 1 || localPort > 65535) {
      throw new Error('Tailscale relay is not ready')
    }
    return { host: '127.0.0.1', port: localPort }
  } finally {
    signal?.removeEventListener('abort', stop)
  }
}

export const yltpApi = typeof yltpRelay === 'undefined' ? undefined : yltpRelay

export async function connectYltpServer(options: {
  serverHost: string
  serverPort: number
  localPort: number
  portStart: number
  portEnd: number
  upMbps: number
}, key = '', rememberKey = false) {
  if (!yltpApi) throw new Error('YLTP is unavailable in this XMCL build')
  const status = await yltpApi.start({
    role: 'client',
    ...options,
    ...(key.trim() ? { key: key.trim() } : {}),
    rememberKey,
  })
  key = ''
  if (!status.active || status.connecting || !status.localPort || !Number.isInteger(status.localPort) || status.localPort > 65535) {
    throw new Error('YLTP client proxy is not ready')
  }
  return { host: '127.0.0.1', port: status.localPort }
}
