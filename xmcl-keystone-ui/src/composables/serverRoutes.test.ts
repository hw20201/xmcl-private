import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

const { relay } = vi.hoisted(() => ({
  relay: {
    start: vi.fn(),
    stop: vi.fn(),
    status: vi.fn(),
    openAuth: vi.fn(),
    reset: vi.fn(),
    onAuthRequired: vi.fn(),
    onState: vi.fn(),
  },
}))
vi.stubGlobal('tailscaleRelay', relay)
const { connectPrivateServer, isTailscaleHost, PrivateRouteError, useServerRoutes } = await import('./serverRoutes')

describe('Tailscale private server routing', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    relay.status.mockResolvedValue({ active: false, connecting: false })
    relay.start.mockResolvedValue({ active: true, connecting: false, localPort: 31234 })
    relay.stop.mockResolvedValue(undefined)
  })
  afterEach(() => vi.unstubAllGlobals())

  it.each([
    ['100.64.0.1', true],
    ['100.127.255.254', true],
    ['server.tailnet.ts.net', true],
    ['Server.Tailnet.TS.NET', true],
    ['fd7a:115c:a1e0::1', true],
    ['fd7a:115c:a1e0:1234::abcd', true],
    ['192.168.1.2', false],
    ['203.0.113.2', false],
    ['100.63.0.1', false],
    ['100.128.0.1', false],
    ['100.64.256.1', false],
    ['host.ts.net.example', false],
    ['bad..ts.net', false],
    ['fd7a:115c:a1e1::1', false],
    ['fd7a:115c:a1e0:xyz::1', false],
    ['host.ts.net:25565', false],
  ] as const)('validates %s', (host, expected) => {
    expect(isTailscaleHost(host)).toBe(expected)
  })

  it('enrolls with the supplied one-time key and gives Minecraft only loopback', async () => {
    const server = await connectPrivateServer({ host: 'server.tailnet.ts.net' }, '  tskey-auth-temporary  ')
    expect(relay.start).toHaveBeenCalledWith({ host: 'server.tailnet.ts.net', port: 25565, authKey: 'tskey-auth-temporary' })
    expect(server).toEqual({ host: '127.0.0.1', port: 31234 })
  })

  it('rejects a new key without forwarding it or disrupting an active identity', async () => {
    relay.status.mockResolvedValue({ active: true, connecting: false, host: 'server.tailnet.ts.net', port: 25565 })
    const pending = connectPrivateServer({ host: 'SERVER.tailnet.ts.net' }, 'tskey-auth-test-only')
    await expect(pending).rejects.toBeInstanceOf(PrivateRouteError)
    await expect(pending).rejects.toMatchObject({ code: 'identity_active' })
    expect(relay.start).not.toHaveBeenCalled()
    expect(relay.stop).not.toHaveBeenCalled()
  })

  it('reuses the exact host of a matching route when no new key is supplied', async () => {
    relay.status.mockResolvedValue({ active: true, connecting: false, host: 'server.tailnet.ts.net', port: 25565 })
    const local = await connectPrivateServer({ host: 'SERVER.tailnet.ts.net' })
    expect(relay.start).toHaveBeenCalledWith({ host: 'server.tailnet.ts.net', port: 25565 })
    expect(local).toEqual({ host: '127.0.0.1', port: 31234 })
    expect(relay.stop).not.toHaveBeenCalled()
  })

  it.each([
    { host: 'other.tailnet.ts.net', port: 25565 },
    { host: 'server.tailnet.ts.net', port: 25566 },
  ])('preserves the existing relay if the destination changes to $host:$port', async (server) => {
    relay.status.mockResolvedValue({ active: true, connecting: false, host: 'server.tailnet.ts.net', port: 25565 })
    await expect(connectPrivateServer(server)).rejects.toMatchObject({ code: 'route_active' })
    expect(relay.start).not.toHaveBeenCalled()
    expect(relay.stop).not.toHaveBeenCalled()
  })

  it('does not start a relay if cancelled during the initial status lookup', async () => {
    const controller = new AbortController()
    const pending = connectPrivateServer({ host: 'server.tailnet.ts.net' }, 'tskey-auth-temporary', controller.signal)
    controller.abort()
    await expect(pending).rejects.toMatchObject({ name: 'AbortError' })
    expect(relay.start).not.toHaveBeenCalled()
    expect(relay.stop).not.toHaveBeenCalled()
  })

  it.each([true, false])('ignores late readiness after cancellation (pre-existing: %s)', async (active) => {
    const controller = new AbortController()
    relay.status.mockResolvedValue({ active, connecting: active, host: 'server.tailnet.ts.net', port: 25565 })
    const { promise, resolve } = Promise.withResolvers<unknown>()
    relay.start.mockReturnValueOnce(promise)
    const pending = connectPrivateServer({ host: 'server.tailnet.ts.net' }, '', controller.signal)
    await vi.waitFor(() => expect(relay.start).toHaveBeenCalledOnce())
    controller.abort()
    resolve({ active: true, connecting: false, localPort: 31337 })
    await expect(pending).rejects.toMatchObject({ name: 'AbortError' })
    expect(relay.stop).toHaveBeenCalledTimes(active ? 0 : 1)
  })

  it('keeps preferences local to the instance and endpoint, including default ports', () => {
    const { isPrivate, setPrivate } = useServerRoutes()
    const server = { host: 'server.tailnet.ts.net' }
    setPrivate('one', server, true)
    expect(isPrivate('one', { host: server.host.toUpperCase(), port: 25565 })).toBe(true)
    expect(isPrivate('two', server)).toBe(false)
    expect(isPrivate('one', { ...server, port: 25566 })).toBe(false)
    setPrivate('one', server, false)
    expect(isPrivate('one', server)).toBe(false)
  })

  it('never returns a private server when the relay has not become ready', async () => {
    relay.start.mockResolvedValue({ active: true, connecting: true, localPort: 31234 })
    await expect(connectPrivateServer({ host: 'server.tailnet.ts.net' })).rejects.toThrow('Tailscale relay is not ready')
  })
})
