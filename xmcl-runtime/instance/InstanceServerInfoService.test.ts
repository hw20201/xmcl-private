import { readServerInfo, ServerInfo, writeServerInfo } from '@xmcl/game-data'
import { parseServerAddress, ServerInfoState } from '@xmcl/runtime-api'
import { mkdtemp, readFile, rm, writeFile } from 'fs-extra'
import { tmpdir } from 'os'
import { join } from 'path'
import { afterEach, describe, expect, test, vi } from 'vitest'

vi.mock('~/app', () => ({
  Inject: () => () => {},
  LauncherAppKey: Symbol('app'),
  kGameDataPath: Symbol('game'),
}))
vi.mock('~/service', () => ({
  AbstractService: class {
    log = vi.fn()
    warn = vi.fn()
    constructor(readonly app: unknown) {}
  },
  ExposeServiceKey: () => () => {},
  ServiceStateManager: class {},
}))

const { InstanceServerInfoService } = await import('./InstanceServerInfoService')
const tailnetHost = 'fd7a:115c:a1e0::1'
const roots: string[] = []

afterEach(async () => {
  await Promise.all(roots.splice(0).map(root => rm(root, { recursive: true, force: true })))
})

async function fixture(entries: Array<{ name: string; ip: string }> = []) {
  const instancePath = await mkdtemp(join(tmpdir(), 'xmcl-server-address-'))
  roots.push(instancePath)
  const serversPath = join(instancePath, 'servers.dat')
  const state = new ServerInfoState()
  const app = { registry: { get: async () => ({ get: () => state }) } }
  const service = new InstanceServerInfoService(app as any, (...paths) => join(instancePath, ...paths))
  const infos = entries.map(entry => Object.assign(new ServerInfo(), { icon: '', acceptTextures: 0 }, entry))
  await writeFile(serversPath, await writeServerInfo(infos))
  const readRows = async () => readServerInfo(await readFile(serversPath))
  return { instancePath, service, state, readRows }
}

describe('InstanceServerInfoService server-address persistence', () => {
  test.each([undefined, 25565, 25566])('saves a tailnet IPv6 host at port %s and publishes the same address', async (port) => {
    const { instancePath, service, state, readRows } = await fixture()
    await service.addServer({ instancePath, host: tailnetHost, port, name: 'Private server' })
    const expectedIp = port === 25566 ? `[${tailnetHost}]:25566` : `[${tailnetHost}]`
    const rows = await readRows()
    expect(rows).toHaveLength(1)
    expect(rows[0]).toMatchObject({ name: 'Private server', ip: expectedIp })
    expect(parseServerAddress(rows[0].ip)).toEqual({ host: tailnetHost, port: port === 25566 ? port : undefined })
    expect(state.serverInfos[0].ip).toBe(expectedIp)
  })

  test('edits an existing bare IPv6 row by its full host without changing another port or name', async () => {
    const { instancePath, service, readRows } = await fixture([
      { name: 'Other port', ip: `[${tailnetHost}]:25566` },
      { name: 'Other name', ip: tailnetHost },
      { name: 'Legacy', ip: tailnetHost },
    ])
    await service.updateServer({
      instancePath, host: tailnetHost, port: 25565, name: 'Legacy',
      update: { host: tailnetHost, name: 'Updated' },
    })
    const rows = await readRows()
    expect(rows.map(({ name, ip }) => ({ name, ip }))).toEqual([
      { name: 'Other port', ip: `[${tailnetHost}]:25566` },
      { name: 'Other name', ip: tailnetHost },
      { name: 'Updated', ip: `[${tailnetHost}]` },
    ])
  })

  test('removes a legacy bare IPv6 row by host, default port and name without relying on its index', async () => {
    const { instancePath, service, state, readRows } = await fixture([
      { name: 'Other port', ip: `[${tailnetHost}]:25566` },
      { name: 'Other name', ip: tailnetHost },
      { name: 'Legacy', ip: tailnetHost },
    ])
    await service.removeServer({ instancePath, host: tailnetHost, name: 'Legacy' })
    expect((await readRows()).map(({ name }) => name)).toEqual(['Other port', 'Other name'])
    expect(state.serverInfos.map(({ name }) => name)).toEqual(['Other port', 'Other name'])
  })

  test('keeps an omitted edit port and clears an explicitly undefined port back to the default', async () => {
    const { instancePath, service, readRows } = await fixture([{ name: 'Private server', ip: `[${tailnetHost}]:25566` }])
    await service.updateServer({
      instancePath, host: tailnetHost, port: 25566,
      update: { host: tailnetHost },
    })
    expect((await readRows())[0].ip).toBe(`[${tailnetHost}]:25566`)
    await service.updateServer({
      instancePath, host: tailnetHost, port: 25566,
      update: { port: undefined },
    })
    expect((await readRows())[0].ip).toBe(`[${tailnetHost}]`)
    await service.removeServer({ instancePath, host: tailnetHost, port: 25565 })
    expect(await readRows()).toEqual([])
  })

  test('saves an already bracketed host without duplicating brackets and matches it on removal', async () => {
    const { instancePath, service, readRows } = await fixture()
    await service.addServer({ instancePath, host: `[${tailnetHost}]`, port: 25566 })
    expect((await readRows())[0].ip).toBe(`[${tailnetHost}]:25566`)
    await service.removeServer({ instancePath, host: `[${tailnetHost}]`, port: 25566 })
    expect(await readRows()).toEqual([])
  })

  test.each(['minecraft.example.ts.net', '100.64.0.10'])('preserves save, edit and delete matching for %s', async (host) => {
    const { instancePath, service, readRows } = await fixture()
    await service.addServer({ instancePath, host, port: 25565, name: 'Server' })
    expect((await readRows())[0].ip).toBe(host)
    await service.updateServer({ instancePath, host, update: { port: 25566 } })
    expect((await readRows())[0].ip).toBe(`${host}:25566`)
    await service.removeServer({ instancePath, host, port: 25566 })
    expect(await readRows()).toEqual([])
  })
})
