import assert from 'node:assert/strict'
import { spawnSync, execFileSync } from 'node:child_process'
import { createHash } from 'node:crypto'
import { mkdtemp, readFile, readdir, rm, stat, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { createRequire } from 'node:module'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath, pathToFileURL } from 'node:url'

const root = resolve(dirname(fileURLToPath(import.meta.url)), '..')
const appDirectory = join(root, 'xmcl-electron-app')
const output = join(appDirectory, 'build', 'output')
const arch = process.arch
const prefix = process.platform === 'win32' ? 'win' : 'linux'
assert(['win32', 'linux'].includes(process.platform), 'Private preview validation supports Windows and Linux')
const unpacked = join(output, `${prefix}${arch === 'arm64' ? '-arm64' : ''}-unpacked`)
const resources = join(unpacked, 'resources')
const appAsar = join(resources, 'app.asar')
const executable = join(unpacked, process.platform === 'win32' ? 'XMCL Tailscale.exe' : 'xmcl')
const helper = join(resources, 'tailscale-relay', `xmcl-tailscale-relay${process.platform === 'win32' ? '.exe' : ''}`)
const yltpTargets = ['win32-x64', 'linux-x64', 'linux-arm64']
const yltpHelper = (target) => join(resources, 'yltp', target, `xmcl-yltp${target.startsWith('win32-') ? '.exe' : ''}`)
const hostYltp = yltpHelper(`${process.platform}-${arch}`)
for (const file of [executable, appAsar, helper, hostYltp, join(unpacked, 'LICENSES.chromium.html')]) {
  assert((await stat(file)).size > 0, `Missing package component: ${file}`)
}
const marker = JSON.parse(await readFile(join(resources, 'xmcl-private-build.json'), 'utf8'))
assert.equal(marker.repository, 'hw20201/xmcl-private')
assert.equal(marker.updates, 'manual-complete-package-only')
assert.equal(marker.revision, execFileSync('git', ['rev-parse', 'HEAD'], { cwd: root, encoding: 'utf8' }).trim())
for (const name of ['XMCL-LICENSE.txt', 'Go-LICENSE.txt', 'Tailscale-LICENSE.txt']) {
  assert((await stat(join(resources, 'licenses', name))).size > 0, `Missing license: ${name}`)
}
const require = createRequire(join(appDirectory, 'package.json'))
const builderRequire = createRequire(require.resolve('app-builder-lib/package.json'))
const asar = await import(pathToFileURL(builderRequire.resolve('@electron/asar')).href)
const entries = asar.listPackage(appAsar).map(name => name.replaceAll('\\', '/'))
assert(entries.includes('/renderer/index.html'), 'Missing production renderer')
assert(entries.includes('/index.js'), 'Missing production main process')
assert(asar.extractFile(appAsar, 'index.js').toString().includes('Private distribution: install updates'), 'Missing private update boundary')

function checkArchitecture(data, name) {
  if (data.subarray(0, 4).equals(Buffer.from([0x7f, 0x45, 0x4c, 0x46]))) {
    assert.equal(process.platform, 'linux', `Unexpected ELF binary: ${name}`)
    assert.equal(data.readUInt16LE(18), arch === 'arm64' ? 183 : 62, `Wrong ELF architecture: ${name}`)
  } else if (data.toString('ascii', 0, 2) === 'MZ') {
    assert.equal(process.platform, 'win32', `Unexpected PE binary: ${name}`)
    assert.equal(data.readUInt16LE(data.readUInt32LE(0x3c) + 4), 0x8664, `Wrong PE architecture: ${name}`)
  } else {
    assert.fail(`Unrecognized executable format: ${name}`)
  }
}
checkArchitecture(await readFile(helper), 'Tailscale relay')
function checkYltpArchitecture(data, target) {
  const [platform, targetArch] = target.split('-')
  if (data.subarray(0, 4).equals(Buffer.from([0x7f, 0x45, 0x4c, 0x46]))) {
    assert.equal(platform, 'linux', `Wrong executable format for YLTP ${target}`)
    assert.equal(data.readUInt16LE(18), targetArch === 'arm64' ? 183 : 62, `Wrong ELF architecture: YLTP ${target}`)
  } else if (data.toString('ascii', 0, 2) === 'MZ') {
    assert.equal(platform, 'win32', `Wrong executable format for YLTP ${target}`)
    assert.equal(data.readUInt16LE(data.readUInt32LE(0x3c) + 4), 0x8664, `Wrong PE architecture: YLTP ${target}`)
  } else {
    assert.fail(`Unrecognized YLTP helper format: ${target}`)
  }
}
for (const target of yltpTargets) {
  checkYltpArchitecture(await readFile(yltpHelper(target)), target)
}
const yltpHelp = spawnSync(hostYltp, ['-version'], { encoding: 'utf8', timeout: 10000 })
assert.equal(yltpHelp.status, 0, `Packaged YLTP helper did not start: ${yltpHelp.stderr || yltpHelp.error}`)
assert((yltpHelp.stdout + yltpHelp.stderr).includes('yltp v'), 'Unexpected YLTP helper version output')
const nativeModules = []
const platformSpecificNotLoaded = []
for (const entry of entries.filter(name => name.endsWith('.node'))) {
  const relative = entry.slice(1)
  const data = asar.extractFile(appAsar, relative)
  // The upstream optional ssh2 crypto adapter is a JavaScript false stub.
  if (data.toString('utf8').trim() === 'module.exports = false;') continue
  // The shared upstream bundle contains this optional Windows-only adapter.
  // getWindowsUtils catches its unavailable-platform load on Linux.
  if (relative === 'windows-utils.node' && process.platform !== 'win32') {
    platformSpecificNotLoaded.push(relative)
    continue
  }
  checkArchitecture(data, relative)
  // Electron supports native modules inside ASAR and extracts them when loaded.
  const nativePath = join(appAsar, relative)
  nativeModules.push(nativePath)
}
assert(nativeModules.some(name => name.endsWith('koffi.node')), 'Missing Koffi native module')
assert(nativeModules.some(name => name.endsWith('node_datachannel.node')), 'Missing WebRTC native module')
const loadModules = [...nativeModules]
let temporaryNativeDirectory
try {
  const msalIndex = nativeModules.findIndex(name => name.endsWith('msal-node-runtime-x64.node'))
  if (msalIndex >= 0) {
    // Match MicrosoftOAuthClient's adjacent DLL layout without touching the app.
    temporaryNativeDirectory = await mkdtemp(join(tmpdir(), 'xmcl-private-native-'))
    const msalNode = join(temporaryNativeDirectory, 'msal-node-runtime.node')
    await writeFile(msalNode, asar.extractFile(appAsar, 'msal-node-runtime-x64.node'))
    await writeFile(join(temporaryNativeDirectory, 'msalruntime.dll'), asar.extractFile(appAsar, 'msalruntime-x64.dll'))
    loadModules[msalIndex] = msalNode
  }
  const load = spawnSync(executable, ['-e', 'for (const file of process.argv.slice(1)) require(file); console.log("native modules loaded")', ...loadModules], {
    env: { ...process.env, ELECTRON_RUN_AS_NODE: '1' }, encoding: 'utf8', timeout: 30000,
  })
  assert.equal(load.status, 0, `Packaged Electron could not load native modules: ${load.stderr || load.error}`)
} finally {
  if (temporaryNativeDirectory) {
    assert.equal(dirname(temporaryNativeDirectory), tmpdir())
    assert(temporaryNativeDirectory.startsWith(join(tmpdir(), 'xmcl-private-native-')))
    await rm(temporaryNativeDirectory, { recursive: true })
  }
}
const help = spawnSync(helper, ['--help'], { encoding: 'utf8', timeout: 10000 })
assert.equal(help.status, 0, `Packaged relay did not start: ${help.stderr || help.error}`)
assert((help.stdout + help.stderr).includes('target-host'), 'Unexpected relay help output')
const artifacts = []
for (const name of await readdir(output)) {
  if (!/\.(exe|zip|AppImage|deb|tar\.xz)$/.test(name)) continue
  const bytes = await readFile(join(output, name))
  const sha256 = createHash('sha256').update(bytes).digest('hex')
  artifacts.push({ name, bytes: bytes.length, sha256 })
}
assert(artifacts.length > 0, 'No complete installer or portable archive was produced')
const report = {
  platform: process.platform, arch, revision: marker.revision,
  bundledRenderer: true, bundledRelay: true, bundledYltp: yltpTargets, privateUpdates: true,
  relayExecutableStarts: true, yltpExecutableStarts: true, nativeModulesLoaded: nativeModules.map(name => name.slice(resources.length + 1)),
  platformSpecificNotLoaded,
  artifacts,
}
await writeFile(join(output, `private-package-verification-${process.platform}-${arch}.json`), JSON.stringify(report, null, 2))
console.log(JSON.stringify(report, null, 2))
