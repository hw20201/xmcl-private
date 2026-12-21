import type { Configuration } from 'electron-builder'
import { execFileSync } from 'child_process'
import { copyFile, mkdir, readdir, writeFile } from 'fs/promises'
import { join } from 'path'
import { PRIVATE_DISTRIBUTION_MARKER, PRIVATE_RELEASES_URL } from '../main/utils/privateDistribution'

/** A package-local profile; ordinary upstream builds keep their existing targets. */
export function privateReleaseConfig(base: Configuration): Configuration {
  const arch = process.arch
  if (arch !== 'x64' && arch !== 'arm64') throw new Error(`Unsupported private package architecture: ${arch}`)
  const targets = (process.env.XMCL_PRIVATE_TARGETS || 'AppImage,deb,tar.xz').split(',')
  if (targets.some(target => !['AppImage', 'deb', 'tar.xz'].includes(target))) {
    throw new Error('XMCL_PRIVATE_TARGETS supports AppImage, deb and tar.xz only')
  }
  const signWindows = process.env.XMCL_WINDOWS_SIGNING === '1'
  if (signWindows && (process.platform !== 'win32' || !process.env.WIN_CSC_LINK || !process.env.WIN_CSC_KEY_PASSWORD)) {
    throw new Error('Private Windows signing requires Windows and the project signing credentials')
  }
  return {
    ...base,
    ...(signWindows ? { forceCodeSigning: true } : {}),
    productName: 'XMCL Tailscale',
    publish: null,
    artifactName: signWindows
      ? 'xmcl-tailscale-${version}-${platform}-${arch}-selfsigned.${ext}'
      : 'xmcl-tailscale-${version}-${platform}-${arch}.${ext}',
    win: {
      ...base.win,
      target: [{ target: 'nsis', arch: ['x64'] }, { target: 'zip', arch: ['x64'] }],
      ...(signWindows ? {
        signtoolOptions: {
          publisherName: 'hw20201 XMCL Tailscale Preview',
          signingHashAlgorithms: ['sha256'],
          rfc3161TimeStampServer: 'http://timestamp.digicert.com',
        },
      } : {}),
    },
    nsis: {
      oneClick: false,
      perMachine: false,
      allowToChangeInstallationDirectory: true,
      artifactName: signWindows
        ? 'xmcl-tailscale-${version}-windows-${arch}-selfsigned-setup.${ext}'
        : 'xmcl-tailscale-${version}-windows-${arch}-setup.${ext}',
    },
    linux: {
      ...base.linux,
      executableName: 'xmcl',
      artifactName: 'xmcl-tailscale-${version}-linux-${arch}.${ext}',
      target: targets.map(target => ({ target, arch: [arch] })),
    },
  }
}

export async function writePrivateDistribution(resourcesDirectory: string, sourceDirectory: string): Promise<void> {
  const revision = execFileSync('git', ['rev-parse', 'HEAD'], { cwd: sourceDirectory, encoding: 'utf8' }).trim()
  await writeFile(join(resourcesDirectory, PRIVATE_DISTRIBUTION_MARKER), JSON.stringify({
    repository: 'hw20201/xmcl-private',
    revision,
    builtAt: new Date().toISOString(),
    updates: 'manual-complete-package-only',
    releases: PRIVATE_RELEASES_URL,
  }, null, 2))
  const licenses = join(resourcesDirectory, 'licenses')
  await mkdir(licenses, { recursive: true })
  await copyFile(join(sourceDirectory, '..', 'LICENSE'), join(licenses, 'XMCL-LICENSE.txt'))
  const relayDirectory = join(sourceDirectory, 'sidecar', 'tailscale-relay')
  const goRoot = execFileSync('go', ['env', 'GOROOT'], { cwd: relayDirectory, encoding: 'utf8' }).trim()
  await copyFile(join(goRoot, 'LICENSE'), join(licenses, 'Go-LICENSE.txt'))
  const tailscaleDirectory = execFileSync('go', ['list', '-m', '-f', '{{.Dir}}', 'tailscale.com'], { cwd: relayDirectory, encoding: 'utf8' }).trim()
  await copyFile(join(tailscaleDirectory, 'LICENSE'), join(licenses, 'Tailscale-LICENSE.txt'))
  const index: Array<{ module: string; version: string; files: string[] }> = []
  for (const sidecar of ['tailscale-relay', 'yltp']) {
    await collectGoModuleLicenses(join(sourceDirectory, 'sidecar', sidecar), licenses, index)
  }
  await writeFile(join(licenses, 'go-modules.json'), JSON.stringify(index, null, 2))
}

/** Copy every dependency license from one Go sidecar into the shared module index. */
async function collectGoModuleLicenses(
  sidecarDirectory: string,
  licenses: string,
  index: Array<{ module: string; version: string; files: string[] }>,
) {
  const modules = execFileSync('go', ['list', '-deps', '-f', '{{if .Module}}{{if not .Module.Main}}{{.Module.Path}}|{{.Module.Version}}|{{.Module.Dir}}{{end}}{{end}}', '.'], {
    cwd: sidecarDirectory, encoding: 'utf8', env: { ...process.env, CGO_ENABLED: '0' },
  }).trim().split(/\r?\n/).filter(Boolean)
  for (const entry of new Set(modules)) {
    const [module, version, directory] = entry.split('|')
    if (!module || !directory) continue
    if (index.some(value => value.module === module && value.version === version)) continue
    const files = (await readdir(directory, { withFileTypes: true }))
      .filter(file => file.isFile() && /^(LICEN[CS]E|COPYING|NOTICE|AUTHORS|COPYRIGHT)([._-].*)?$/i.test(file.name))
      .map(file => file.name)
    const destination = join(licenses, 'go-modules', encodeURIComponent(module) + '@' + version)
    await mkdir(destination, { recursive: true })
    for (const file of files) await copyFile(join(directory, file), join(destination, file))
    index.push({ module, version, files })
  }
}
